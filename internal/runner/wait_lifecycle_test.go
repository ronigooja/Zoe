package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/contracts"
	"github.com/ronigooja/Zoe/internal/agents/opencode"
)

func TestBuildPromptUsesResumeClaimOnlyWhenQuestionAndAnswerPresent(t *testing.T) {
	plain := testClaim()
	plain.Goal = "goal"
	if got := buildPrompt(plain); strings.Contains(got, "user was asked") {
		t.Fatalf("plain prompt resumed: %q", got)
	}
	resumed := plain
	resumed.ResumeQuestion = "What?"
	resumed.ResumeAnswer = "Do it"
	f := completingRuntimeFake()
	e := testEngine(t, f, &controlFake{}, openTestJournal(t))
	if err := e.Process(context.Background(), resumed); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.promptText, "What?") || !strings.Contains(f.promptText, "Do it") {
		t.Fatalf("production resume prompt=%q", f.promptText)
	}
}

func TestUntrustedFormDoesNotAuthorizeAnswerOrStartWait(t *testing.T) {
	f := completingRuntimeFake()
	form := clarificationForm("permission-like", "Proceed?")
	form.Fields[0]["key"] = "custom"
	f.pendingForms = []opencode.FormRequest{form}
	c := &controlFake{}
	auth := &authorizationFake{request: form.ID, decision: "answer"}
	e := testEngine(t, f, c, openTestJournal(t))
	e.Control = struct {
		*controlFake
		*authorizationFake
	}{c, auth}
	claim := testClaim()
	claim.Budget.HardDeadline = time.Now().Add(-time.Second)
	if err := e.Process(testContext(t), claim); err != nil {
		t.Fatal(err)
	}
	if auth.calls != 0 || len(f.formsReplied) != 0 || kinds(c) != "dispatch_started,dispatch_bound,runtime_terminated" || c.observations[2].Error != "run_deadline_exceeded" {
		t.Fatalf("untrusted form entered a Zoe wait: authorization calls=%d replies=%v observations=%+v", auth.calls, f.formsReplied, c.observations)
	}
}

func TestNewBindingDoesNotInheritTrackedClarification(t *testing.T) {
	ctx := t.Context()
	j := openTestJournal(t)
	claim := seedRuntimePhase(t, j, "prompt_sent")
	f := &runtimeFake{}
	c := &controlFake{}
	e := testEngine(t, f, c, j)
	form := clarificationForm("same-id", "What?")
	if err := e.offerClarification(ctx, claim, RuntimeBinding{SessionID: "session"}, form, ""); err != nil {
		t.Fatal(err)
	}
	b := RuntimeBinding{SessionID: "replacement"}
	if err := j.SetRotationSession(ctx, claim.RunID, claim.AttemptID, claim.Fence, b.SessionID, "prompt_sent"); err != nil {
		t.Fatal(err)
	}
	entry, _, err := j.Entry(ctx, claim.RunID)
	if err != nil || entry.WaitingRequestID != "" {
		t.Fatalf("entry=%+v err=%v", entry, err)
	}
	f.pendingForms = []opencode.FormRequest{form}
	if waiting, _, err := e.monitorClarification(ctx, claim, b, entry, f); err != nil || !waiting {
		t.Fatalf("waiting=%t err=%v", waiting, err)
	}
	if kinds(c) != "worker_question,worker_question" || c.observations[0].ObservationID == c.observations[1].ObservationID || c.observations[1].RuntimeSessionID != b.SessionID || strings.Contains(string(c.observations[1].Result), "superseded_request_id") {
		t.Fatalf("new binding reused old question: %+v", c.observations)
	}
}

func TestUnknownFormsDoNotSupersedeActiveClarification(t *testing.T) {
	ctx := t.Context()
	j := openTestJournal(t)
	claim := seedRuntimePhase(t, j, "prompt_sent")
	f := &runtimeFake{}
	c := &controlFake{}
	e := testEngine(t, f, c, j)
	b := RuntimeBinding{SessionID: "session"}
	if err := e.offerClarification(ctx, claim, b, clarificationForm("old", "What?"), ""); err != nil {
		t.Fatal(err)
	}
	entry, _, err := j.Entry(ctx, claim.RunID)
	if err != nil {
		t.Fatal(err)
	}
	f.formPoll = func(RuntimeBinding) ([]opencode.FormRequest, error) {
		return []opencode.FormRequest{clarificationForm("new", "What?")}, errors.New("incomplete read")
	}
	if waiting, _, err := e.monitorClarification(ctx, claim, b, entry, f); err != nil || !waiting || kinds(c) != "worker_question" {
		t.Fatalf("changed active wait on failed read: waiting=%v err=%v observations=%+v", waiting, err, c.observations)
	}
}

func TestWaitingQuestionStopAbortsAndEmitsProof(t *testing.T) {
	f := completingRuntimeFake()
	f.done = false
	f.pendingForms = []opencode.FormRequest{clarificationForm("q", "What?")}
	c := &stopAfterQuestionControl{}
	e := &Engine{Control: c, Runtime: f, Journal: openTestJournal(t), Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
	if err := e.Process(context.Background(), testClaim()); err != nil {
		t.Fatal(err)
	}
	if f.aborts != 1 || f.terminates != 1 || kinds(&c.controlFake) != "dispatch_started,dispatch_bound,worker_question,stop_confirmed" {
		t.Fatalf("aborts=%d terminates=%d observations=%s", f.aborts, f.terminates, kinds(&c.controlFake))
	}
	if c.observations[len(c.observations)-1].TerminationProof == nil {
		t.Fatal("stop observation lacks termination proof")
	}
}

type stopAfterQuestionControl struct{ controlFake }

func (c *stopAfterQuestionControl) Control(context.Context, string) (contracts.RunControl, error) {
	for _, o := range c.observations {
		if o.Kind == "worker_question" {
			return contracts.RunControl{DesiredControl: "stop"}, nil
		}
	}
	return contracts.RunControl{DesiredControl: "run"}, nil
}

func TestWaitingRunUsesWaitLimitInsteadOfGenericDeadline(t *testing.T) {
	f := completingRuntimeFake()
	f.done = false
	f.pendingForms = []opencode.FormRequest{clarificationForm("q", "What?")}
	c := &controlFake{}
	j := openTestJournal(t)
	claim := testClaim()
	claim.Budget.HardDeadline = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := testEngine(t, f, c, j)
	e.WaitLimit = time.Hour
	clock := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	e.Now = func() time.Time { return clock }
	reported := make(chan struct{})
	c.onObserve = func(o contracts.RunnerObservation) {
		if o.Kind == "worker_question" {
			close(reported)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-reported
		cancel()
	}()
	if err := e.Process(ctx, claim); err == nil {
		t.Fatal("waiting run unexpectedly completed")
	}
	if f.aborts != 0 || kinds(c) != "dispatch_started,dispatch_bound,worker_question" {
		t.Fatalf("waiting deadline behavior aborts=%d observations=%s", f.aborts, kinds(c))
	}
}

func TestWaitingJournalRecoveryReportsReplacementNotSameQuestion(t *testing.T) {
	f := completingRuntimeFake()
	f.done = false
	c := &controlFake{}
	j := openTestJournal(t)
	claim := seedRuntimePhase(t, j, "prompt_sent")
	e := testEngine(t, f, c, j)
	b := RuntimeBinding{SessionID: "session"}
	if err := e.offerClarification(t.Context(), claim, b, clarificationForm("q1", "Same topic?"), ""); err != nil {
		t.Fatal(err)
	}
	first := c.observations[0]
	c.observations = nil
	polls := 0
	f.formPoll = func(RuntimeBinding) ([]opencode.FormRequest, error) {
		polls++
		if polls < 3 {
			return []opencode.FormRequest{clarificationForm("q2", "Same topic?"), clarificationForm("q1", "Same topic?")}, nil
		}
		return []opencode.FormRequest{clarificationForm("q2", "Same topic?")}, nil
	}
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	c.onObserve = func(o contracts.RunnerObservation) {
		if o.Kind == "worker_question" {
			cancel()
		}
	}
	if err := e.Reconcile(ctx, claim); err == nil {
		t.Fatal("expected cancellation after replacement was reported")
	}
	if polls != 3 || f.creates != 0 || f.prompts != 0 || kinds(c) != "worker_question" || c.observations[0].ObservationID == first.ObservationID || !strings.Contains(string(c.observations[0].Result), `"request_id":"q2"`) || !strings.Contains(string(c.observations[0].Result), `"superseded_request_id":"q1"`) {
		t.Fatalf("recovery skipped replacement or replayed first question: %+v", c.observations)
	}
	entry, _, err := j.Entry(t.Context(), claim.RunID)
	if err != nil || entry.Phase != "waiting_question" || entry.WaitingRequestID != "q2" {
		t.Fatalf("entry=%+v err=%v", entry, err)
	}
}
