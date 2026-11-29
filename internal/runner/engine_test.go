package runner

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ronigooja/Zoe/internal/limits"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/contracts"
	"github.com/ronigooja/Zoe/internal/agents/opencode"
)

// This fixture is copied from the real OpenCode GET /api/session/{id}/message shape.
// The old envelope-only test fixtures do not exercise production decoding.
//
//go:embed testdata/real_messages.json
var realMessagesJSON []byte

//go:embed testdata/real_models.json
var realModelsJSON []byte

type runtimeFake struct {
	aborts, creates, terminates int
	prompts                     int
	calls                       []string
	promptText                  string
	promptBinding               RuntimeBinding
	createdSpecs                []RuntimeSpec
	live                        map[string]bool
	liveAtBoundary              []string
	createErr                   error
	promptErr                   error
	messageErrors               int
	messageBindings             []string
	done                        bool
	result                      opencode.Message
	messages                    []opencode.Message
	rotationMessages            []opencode.Message
	pendingPermissions          []opencode.PermissionRequest
	pendingForms                []opencode.FormRequest
	formsReplied                []string
	formAnswers                 []map[string]any
	permissionsReplied          []string
	onStatus                    func()
	contextWindow               int64
	contextWindowErr            error
	contextWindowCalls          int32
	permissionPoll              func(RuntimeBinding) ([]opencode.PermissionRequest, error)
	formPoll                    func(RuntimeBinding) ([]opencode.FormRequest, error)
}

func (f *runtimeFake) ContextWindow(context.Context, string) (int64, error) {
	atomic.AddInt32(&f.contextWindowCalls, 1)
	if f.contextWindowErr != nil {
		return 0, f.contextWindowErr
	}
	if f.contextWindow != 0 {
		return f.contextWindow, nil
	}
	return 20, nil
}

func (f *runtimeFake) PendingPermissions(_ context.Context, b RuntimeBinding) ([]opencode.PermissionRequest, error) {
	if f.permissionPoll != nil {
		return f.permissionPoll(b)
	}
	return f.pendingPermissions, nil
}
func (f *runtimeFake) PendingForms(_ context.Context, b RuntimeBinding) ([]opencode.FormRequest, error) {
	if f.formPoll != nil {
		return f.formPoll(b)
	}
	return f.pendingForms, nil
}
func (f *runtimeFake) ReplyForm(_ context.Context, _ RuntimeBinding, formID string, answer map[string]any) error {
	f.formsReplied = append(f.formsReplied, formID)
	f.formAnswers = append(f.formAnswers, answer)
	f.pendingForms = nil
	f.done = true
	return nil
}
func (f *runtimeFake) ReplyPermission(_ context.Context, _ RuntimeBinding, requestID string, _ opencode.PermissionDecision, _ string) error {
	f.permissionsReplied = append(f.permissionsReplied, requestID)
	f.pendingPermissions = nil
	f.done = true
	return nil
}

func (f *runtimeFake) Create(_ context.Context, spec RuntimeSpec) (RuntimeBinding, error) {
	if f.createErr != nil {
		return RuntimeBinding{}, f.createErr
	}
	f.creates++
	f.createdSpecs = append(f.createdSpecs, spec)
	f.calls = append(f.calls, "Create")
	id := "session"
	if f.creates > 1 {
		id += "-" + fmt.Sprint(f.creates)
	}
	if f.live == nil {
		f.live = map[string]bool{}
	}
	f.live[id] = true
	return RuntimeBinding{SessionID: id}, nil
}
func (f *runtimeFake) Prompt(_ context.Context, b RuntimeBinding, prompt string) error {
	f.prompts++
	f.calls = append(f.calls, "Prompt")
	f.promptBinding, f.promptText = b, prompt
	if b.SessionID != "session" {
		f.liveAtBoundary = liveSessions(f)
	}
	return f.promptErr
}
func (f *runtimeFake) Status(context.Context, RuntimeBinding) (map[string]opencode.Status, error) {
	if f.onStatus != nil {
		f.onStatus()
	}
	if f.done {
		return map[string]opencode.Status{"session": {Type: "idle"}}, nil
	}
	return map[string]opencode.Status{"session": {Type: "busy"}}, nil
}
func (f *runtimeFake) Messages(_ context.Context, b RuntimeBinding) ([]opencode.Message, error) {
	f.calls = append(f.calls, "Messages")
	f.messageBindings = append(f.messageBindings, b.SessionID)
	if f.messageErrors > 0 {
		f.messageErrors--
		return nil, errors.New("message polling unavailable")
	}
	if b.SessionID != "session" && f.rotationMessages != nil {
		return f.rotationMessages, nil
	}
	if f.done {
		if f.messages != nil {
			return f.messages, nil
		}
		return []opencode.Message{f.result}, nil
	}
	if f.messages != nil {
		return f.messages, nil
	}
	return nil, nil
}
func (f *runtimeFake) Abort(context.Context, RuntimeBinding) error { f.aborts++; return nil }
func (f *runtimeFake) Terminate(_ context.Context, b RuntimeBinding) (string, error) {
	f.terminates++
	if f.live != nil {
		f.live[b.SessionID] = false
	}
	return b.SessionID, nil
}
func (f *runtimeFake) FindRotationSession(context.Context, string, string) (RuntimeBinding, error) {
	for id, live := range f.live {
		if live && id != "session" {
			return RuntimeBinding{SessionID: id}, nil
		}
	}
	return RuntimeBinding{}, errors.New("replacement session not found")
}

type controlFake struct {
	observations []contracts.RunnerObservation
	onObserve    func(contracts.RunnerObservation)
}

func (*controlFake) Claim(context.Context) (*contracts.JobClaim, error)    { return nil, ErrNoClaim }
func (*controlFake) Current(context.Context) ([]contracts.JobClaim, error) { return nil, nil }
func (*controlFake) Control(context.Context, string) (contracts.RunControl, error) {
	return contracts.RunControl{}, nil
}
func (c *controlFake) Observe(_ context.Context, _ string, o contracts.RunnerObservation) error {
	c.observations = append(c.observations, o)
	if c.onObserve != nil {
		c.onObserve(o)
	}
	return nil
}
func testClaim() contracts.JobClaim {
	return contracts.JobClaim{RunID: "run", TaskID: "task", AttemptID: "attempt", ProfileID: "profile", Harness: "opencode", RuntimeRouteID: "runtime", ModelRouteID: "model", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Role: "worker", Agent: "zoe-worker", Fence: 1, Budget: contracts.RunBudgetSnapshot{MaxToolSteps: 1}}
}

func TestValidateClaimRequiresAgent(t *testing.T) {
	c := testClaim()
	if err := validateClaim(c); err != nil {
		t.Fatalf("valid claim rejected: %v", err)
	}
	c.Agent = ""
	if err := validateClaim(c); err == nil {
		t.Fatal("claim without an agent was accepted")
	}
}

func TestMessageTextShapesAndWhitespace(t *testing.T) {
	cases := []struct {
		name string
		m    opencode.Message
		want string
		text bool
	}{
		{"legacy parts", opencode.Message{Parts: []map[string]any{{"text": "one"}, {"type": "tool"}, {"text": " two"}}}, "one two", true},
		{"v2 content", opencode.Message{Content: []map[string]any{{"type": "text", "text": "v2"}}}, "v2", true},
		{"parts win", opencode.Message{Parts: []map[string]any{{"text": "parts"}}, Content: []map[string]any{{"text": "content"}}}, "parts", true},
		{"empty", opencode.Message{}, "", false},
		{"non text", opencode.Message{Parts: []map[string]any{{"type": "tool", "input": "x"}}}, "", false},
		{"whitespace", opencode.Message{Parts: []map[string]any{{"text": " \n\t"}}}, " \n\t", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := messageText(tc.m); got != tc.want {
				t.Fatalf("messageText=%q want %q", got, tc.want)
			}
			if got := hasMessageText(tc.m); got != tc.text {
				t.Fatalf("hasMessageText=%v want %v", got, tc.text)
			}
		})
	}
}

func TestEmitMessageTruncatesAssistantOutputToCapAndKeepsJSONValid(t *testing.T) {
	j := openTestJournal(t)
	c := testClaim()
	if _, err := j.SaveClaim(context.Background(), c, RuntimeSpec{RunID: c.RunID, AttemptID: c.AttemptID, Fence: "1", Prompt: "p"}, "claimed"); err != nil {
		t.Fatal(err)
	}
	control := &controlFake{}
	e := &Engine{Control: control, Journal: j}
	long := strings.Repeat("x", 20001)
	if err := e.emitMessage(context.Background(), c, "result", "runtime", "done", opencode.Message{Parts: []map[string]any{{"text": long}}}); err != nil {
		t.Fatal(err)
	}
	if len(control.observations) != 1 {
		t.Fatalf("observations=%d", len(control.observations))
	}
	var result map[string]any
	if err := json.Unmarshal(control.observations[0].Result, &result); err != nil {
		t.Fatal(err)
	}
	if len(result["assistant_output"].(string)) != 20000 || result["assistant_output_truncated"] != true {
		t.Fatalf("result=%+v", result)
	}
}

func TestRuntimeProcessUsesHostSessionInterruptionProof(t *testing.T) {
	f := &runtimeFake{done: true}
	m := opencode.Message{}
	m.Info.Role = "assistant"
	m.Info.Time.Completed = 1
	m.Info.Finish = "stop"
	f.result = m
	c := &controlFake{}
	j := openTestJournal(t)
	e := &Engine{Control: c, Runtime: f, Journal: j, Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
	if err := e.Process(context.Background(), testClaim()); err != nil {
		t.Fatal(err)
	}
	want := []string{"dispatch_started", "dispatch_bound", "result", "runtime_terminated"}
	var got []string
	for _, o := range c.observations {
		got = append(got, o.Kind)
	}
	if f.creates != 1 || f.terminates != 1 || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("runtime lifecycle=%+v observation kinds=%v, want %v", f, got, want)
	}
	last := c.observations[len(c.observations)-1]
	bound := c.observations[1]
	if last.TerminationProof == nil || !last.TerminationProof.RuntimeRequestsDrained || last.TerminationProof.Method != "session_interrupted" || last.TerminationProof.Source != "runner_host_session" || last.TerminationProof.RuntimeSessionID != "session" || last.TerminationProof.RuntimeContainerID != "" {
		t.Fatalf("termination proof=%+v", last.TerminationProof)
	}
	if bound.RuntimeSessionID != "session" || bound.RuntimeContainerID != "" || len(bound.ExternalEffects) != 1 || bound.ExternalEffects[0].Kind != "runtime_create" || bound.ExternalEffects[0].Status != "created" {
		t.Fatalf("dispatch_bound=%+v", bound)
	}
	if string(bound.Result) != `{"fresh_model_conversation":true}` {
		t.Fatalf("fresh binding hint=%s", bound.Result)
	}
}

func TestCompletionRetriesUnknownOrRacingRequests(t *testing.T) {
	for _, scenario := range []string{"permission error", "form error", "permission arrives", "form arrives"} {
		t.Run(scenario, func(t *testing.T) {
			f := &runtimeFake{done: true}
			f.result.Info.Role = "assistant"
			f.result.Info.Time.Completed = 1
			f.result.Info.Finish = "stop"
			c := &controlFake{}
			permissionCalls, formCalls := 0, 0
			check := func(b RuntimeBinding) {
				if b.SessionID != "session" || f.terminates != 0 {
					t.Fatalf("poll binding=%+v terminates=%d", b, f.terminates)
				}
				for _, o := range c.observations {
					if o.Kind == "result" || o.Kind == "runtime_terminated" {
						t.Fatalf("premature observation: %+v", o)
					}
				}
			}
			f.permissionPoll = func(b RuntimeBinding) ([]opencode.PermissionRequest, error) {
				check(b)
				permissionCalls++
				if permissionCalls == 2 {
					switch scenario {
					case "permission error":
						return nil, errors.New("unknown")
					case "permission arrives":
						return []opencode.PermissionRequest{{ID: "late"}}, nil
					}
				}
				return nil, nil
			}
			f.formPoll = func(b RuntimeBinding) ([]opencode.FormRequest, error) {
				check(b)
				formCalls++
				if formCalls == 2 {
					switch scenario {
					case "form error":
						return nil, errors.New("unknown")
					case "form arrives":
						return []opencode.FormRequest{{ID: "late"}}, nil
					}
				}
				return nil, nil
			}
			e := &Engine{Control: c, Runtime: f, Journal: openTestJournal(t), Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
			if err := e.Process(context.Background(), testClaim()); err != nil {
				t.Fatal(err)
			}
			if permissionCalls < 4 || formCalls < 4 || f.terminates != 1 {
				t.Fatalf("polls=%d,%d terminates=%d", permissionCalls, formCalls, f.terminates)
			}
			counts := map[string]int{}
			for _, o := range c.observations {
				counts[o.Kind]++
			}
			last := c.observations[len(c.observations)-1]
			if counts["result"] != 1 || counts["runtime_terminated"] != 1 || last.TerminationProof == nil || !last.TerminationProof.RuntimeRequestsDrained {
				t.Fatalf("observations=%+v", c.observations)
			}
		})
	}
}

func TestReseededWorkerBindingDoesNotClaimFreshConversation(t *testing.T) {
	for _, mode := range []string{"reconcile", "existing-journal", "imported-context"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			claim := testClaim()
			j := openTestJournal(t)
			if mode == "existing-journal" {
				if _, err := j.SaveClaim(ctx, claim, RuntimeSpec{RunID: claim.RunID, AttemptID: claim.AttemptID, Fence: "1", Model: "model", ModelRouteID: claim.ModelRouteID, Agent: claim.Agent, Prompt: buildPrompt(claim)}, "claimed"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "imported-context" {
				claim.PriorContexts = []contracts.TaskPriorContext{{TaskID: "previous"}}
			}
			f := &runtimeFake{done: true}
			f.result.Info.Role = "assistant"
			f.result.Info.Time.Completed = 1
			f.result.Info.Finish = "stop"
			c := &controlFake{}
			e := &Engine{Control: c, Runtime: f, Journal: j, Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
			process := e.Process
			if mode == "reconcile" {
				process = e.Reconcile
			}
			if err := process(ctx, claim); err != nil {
				t.Fatal(err)
			}
			for _, o := range c.observations {
				if o.Kind == "dispatch_bound" {
					if o.Result != nil {
						t.Fatalf("reseeded binding hint=%s", o.Result)
					}
					return
				}
			}
			t.Fatal("fixture did not establish a binding")
		})
	}
}

func TestObservationEmittersReplayStoredBodyAfterRestart(t *testing.T) {
	ctx := context.Background()
	j := openTestJournal(t)
	c := testClaim()
	spec := RuntimeSpec{RunID: c.RunID, AttemptID: c.AttemptID, Fence: "1", Prompt: buildPrompt(c)}
	if _, err := j.SaveClaim(ctx, c, spec, "claimed"); err != nil {
		t.Fatal(err)
	}
	if err := j.SetSession(ctx, c.RunID, c.AttemptID, c.Fence, "session-a", "bound"); err != nil {
		t.Fatal(err)
	}
	if err := j.SetContainer(ctx, c.RunID, c.AttemptID, c.Fence, "container-a"); err != nil {
		t.Fatal(err)
	}

	clock := time.Date(2026, time.November, 3, 7, 0, 0, 0, time.UTC)
	newEngine := func(control *controlFake) *Engine {
		return &Engine{Control: control, Journal: j, Now: func() time.Time { return clock }}
	}
	assertReplay := func(name string, first func(*Engine) error, second func(*Engine) error) {
		t.Helper()
		firstControl := &controlFake{}
		if err := first(newEngine(firstControl)); err != nil {
			t.Fatalf("%s first emit: %v", name, err)
		}
		if len(firstControl.observations) != 1 {
			t.Fatalf("%s first observations=%d, want 1", name, len(firstControl.observations))
		}
		want := firstControl.observations[0]
		clock = clock.Add(time.Minute)
		if err := j.SetSession(ctx, c.RunID, c.AttemptID, c.Fence, "session-b", "bound"); err != nil {
			t.Fatal(err)
		}
		secondControl := &controlFake{}
		if err := second(newEngine(secondControl)); err != nil {
			t.Fatalf("%s replay: %v", name, err)
		}
		if len(secondControl.observations) != 1 {
			t.Fatalf("%s replay observations=%d, want 1", name, len(secondControl.observations))
		}
		got := secondControl.observations[0]
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s replay body=%+v, want identical body %+v", name, got, want)
		}
		var count int
		if err := j.db.QueryRowContext(ctx, `SELECT count(*) FROM journal_observations WHERE observation_id=?`, want.ObservationID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("%s journal rows=%d, want 1", name, count)
		}
	}

	assertReplay("session_rotated",
		func(e *Engine) error { return e.emitSessionRotated(ctx, c, "session-a", "session-b", 1) },
		func(e *Engine) error { return e.emitSessionRotated(ctx, c, "session-a", "session-b", 1) })
	assertReplay("pending",
		func(e *Engine) error {
			return e.emitPending(ctx, c, "waiting_question", map[string]any{"question": "continue?"})
		},
		func(e *Engine) error {
			return e.emitPending(ctx, c, "waiting_question", map[string]any{"question": "continue?"})
		})
	assertReplay("emit",
		func(e *Engine) error { return e.emit(ctx, c, "result", "runtime", "done", nil, nil) },
		func(e *Engine) error { return e.emit(ctx, c, "result", "runtime", "done", nil, nil) })
	assertReplay("message",
		func(e *Engine) error {
			return e.emitMessage(ctx, c, "result", "runtime", "done", opencode.Message{ID: "message-1", Parts: []map[string]any{{"text": "done"}}})
		},
		func(e *Engine) error {
			return e.emitMessage(ctx, c, "result", "runtime", "done", opencode.Message{ID: "message-1", Parts: []map[string]any{{"text": "done"}}})
		})
}

// Catches the old newest-first assumption: the terminal idle item is first.
func TestRuntimeProcessNewestFirstMessagesReachesResultAndTermination(t *testing.T) {
	f := completingRuntimeFake()
	f.messages = []opencode.Message{
		{ID: "msg_002", Type: "idle", Outcome: "succeeded", Time: struct {
			Created   int64 `json:"created"`
			Completed int64 `json:"completed"`
		}{Created: 2}},
		{ID: "msg_001", Type: "assistant", Time: struct {
			Created   int64 `json:"created"`
			Completed int64 `json:"completed"`
		}{Created: 1}},
	}
	c := &controlFake{}
	e := testEngine(t, f, c, openTestJournal(t))
	if err := e.Process(testContext(t), testClaim()); err != nil {
		t.Fatal(err)
	}
	if got := kinds(c); got != "dispatch_started,dispatch_bound,result,runtime_terminated" {
		t.Fatalf("observation kinds=%s", got)
	}
}
func TestRuntimeAbortOnToolStepLimit(t *testing.T) {
	f := &runtimeFake{messages: []opencode.Message{executedToolMessage(), executedToolMessage()}}
	c := &controlFake{}
	e := testEngine(t, f, c, openTestJournal(t))
	if err := e.Process(testContext(t), testClaim()); err != nil {
		t.Fatal(err)
	}
	if f.aborts != 1 || f.terminates != 1 || c.observations[len(c.observations)-1].Error != "tool_step_limit" {
		t.Fatalf("aborts=%d terminates=%d observations=%s", f.aborts, f.terminates, kinds(c))
	}
}

func TestRuntimeCompletesAtToolStepLimit(t *testing.T) {
	f := &runtimeFake{done: true, messages: completedToolRun(1)}
	c := &controlFake{}
	if err := testEngine(t, f, c, openTestJournal(t)).Process(testContext(t), testClaim()); err != nil {
		t.Fatal(err)
	}
	if f.aborts != 0 || f.terminates != 1 || kinds(c) != "dispatch_started,dispatch_bound,result,runtime_terminated" || c.observations[len(c.observations)-1].Error != "completed" {
		t.Fatalf("aborts=%d terminates=%d observations=%s", f.aborts, f.terminates, kinds(c))
	}
}

func TestMonitorJournalReadFailureDoesNotTerminate(t *testing.T) {
	j := openTestJournal(t)
	claim := seedRuntimePhase(t, j, "waiting_question")
	claim.Budget.HardDeadline = time.Now().Add(-time.Minute)
	f := &runtimeFake{done: true, messages: completedToolRun(1), onStatus: func() { _ = j.db.Close() }}
	c := &controlFake{}
	engine := testEngine(t, f, c, j)
	engine.Runtime = struct{ Runtime }{f}
	if err := engine.monitor(testContext(t), claim, RuntimeBinding{SessionID: "session"}); err == nil {
		t.Fatal("monitor did not return the journal read failure")
	}
	if f.aborts != 0 || f.terminates != 0 || len(c.observations) != 0 {
		t.Fatalf("aborts=%d terminates=%d observations=%s", f.aborts, f.terminates, kinds(c))
	}
}

func completedToolRun(steps int) []opencode.Message {
	idle := opencode.Message{Type: "idle", Outcome: "succeeded"}
	idle.Time.Created = 3
	final := opencode.Message{Type: "assistant", Finish: "stop", Content: []map[string]any{{"type": "text", "text": "done"}}}
	final.Time.Created = 2
	msgs := []opencode.Message{idle, final}
	for range steps {
		tool := executedToolMessage()
		tool.Time.Created = 1
		msgs = append(msgs, tool)
	}
	return msgs
}

func executedToolMessage() opencode.Message {
	return opencode.Message{Type: "assistant", Content: []map[string]any{{"type": "tool", "time": map[string]any{"ran": float64(1)}}}}
}

func TestRuntimeBelowToolStepLimitRecoversFromPollError(t *testing.T) {
	f := completingRuntimeFake()
	f.messageErrors = 1
	f.messages = []opencode.Message{executedToolMessage(), {Type: "idle", Outcome: "succeeded"}}
	f.messages[1].Time.Created = 2
	c := &controlFake{}
	e := testEngine(t, f, c, openTestJournal(t))
	claim := testClaim()
	claim.Budget.MaxToolSteps = 2
	if err := e.Process(testContext(t), claim); err != nil {
		t.Fatal(err)
	}
	if len(f.messageBindings) != 2 || f.aborts != 0 || kinds(c) != "dispatch_started,dispatch_bound,result,runtime_terminated" {
		t.Fatalf("polls=%d aborts=%d observations=%s", len(f.messageBindings), f.aborts, kinds(c))
	}
}

func TestRuntimeToolStepBaselineExcludesPriorRun(t *testing.T) {
	f := completingRuntimeFake()
	c := &controlFake{}
	e := testEngine(t, f, c, openTestJournal(t))
	prior := testClaim()
	f.messages = []opencode.Message{executedToolMessage(), executedToolMessage()}
	if err := e.Process(testContext(t), prior); err != nil {
		t.Fatal(err)
	}
	next := prior
	next.RunID = "continued-run"
	next.RuntimeSessionID = "session"
	f.rotationMessages = []opencode.Message{f.result}
	if err := e.Process(testContext(t), next); err != nil {
		t.Fatal(err)
	}
	if f.aborts != 1 || !reflect.DeepEqual(f.messageBindings, []string{"session", "session-2"}) || c.observations[len(c.observations)-1].Error != "completed" {
		t.Fatalf("bindings=%v aborts=%d observations=%s", f.messageBindings, f.aborts, kinds(c))
	}
}

func TestToolStepBudgetSurvivesRotationRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, reason  string
		steps, aborts int
	}{
		{"exact cap", "completed", 1, 0},
		{"over cap", "tool_step_limit", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := openTestJournal(t)
			c := testClaim()
			c.Budget.MaxToolSteps = 2
			ctx := testContext(t)
			if _, err := j.SaveClaim(ctx, c, RuntimeSpec{}, "claimed"); err != nil {
				t.Fatal(err)
			}
			if err := j.BeginRotation(ctx, c.RunID, c.AttemptID, c.Fence, "session", "snapshot", 1, 1); err != nil {
				t.Fatal(err)
			}
			if err := j.SetRotationSession(ctx, c.RunID, c.AttemptID, c.Fence, "session-2", "prompt_sent"); err != nil {
				t.Fatal(err)
			}
			f := &runtimeFake{rotationMessages: completedToolRun(tc.steps)}
			runtime := &toolStepPagingFake{runtimeFake: f}
			control := &controlFake{}
			engine := testEngine(t, f, control, j)
			engine.Runtime = runtime
			if err := engine.Process(ctx, c); err != nil {
				t.Fatal(err)
			}
			if runtime.stopAt != 2 {
				t.Fatalf("paging target=%d, want one beyond the remaining allowance", runtime.stopAt)
			}
			var terminalReasons []string
			for _, obs := range control.observations {
				if obs.Kind == "runtime_terminated" {
					terminalReasons = append(terminalReasons, obs.Error)
				}
			}
			if f.aborts != tc.aborts || f.creates != 0 || f.terminates != 1 || !reflect.DeepEqual(terminalReasons, []string{tc.reason}) {
				t.Fatalf("aborts=%d creates=%d terminates=%d terminal reasons=%v", f.aborts, f.creates, f.terminates, terminalReasons)
			}
		})
	}
}

type toolStepPagingFake struct {
	*runtimeFake
	stopAt int64
}

func (f *toolStepPagingFake) MessagesWithToolSteps(ctx context.Context, b RuntimeBinding, stopAt int64) ([]opencode.Message, int64, error) {
	f.stopAt = stopAt
	msgs, err := f.Messages(ctx, b)
	return msgs, opencode.ToolSteps(msgs), err
}

func assistantUsage(input, output, read, write int64) opencode.Message {
	var m opencode.Message
	m.Info.Role = "assistant"
	m.Info.Time.Created = 1
	m.Info.Time.Completed = 2
	m.Info.Finish = "stop"
	m.Info.Tokens.Input = input
	m.Info.Tokens.Output = output
	m.Info.Tokens.Cache.Read = read
	m.Info.Tokens.Cache.Write = write
	m.Parts = []map[string]any{{"type": "text", "text": "summary from prior session"}}
	return m
}

func TestContextUsageBelowBudgetDoesNotRotate(t *testing.T) {
	f := completingRuntimeFake()
	f.result = assistantUsage(2, 2, 1, 1)
	e := testEngine(t, f, &controlFake{}, openTestJournal(t))
	e.Limits = withLimit(t, e.Limits, "runner_context_max_tokens", 10)
	if err := e.Process(testContext(t), testClaim()); err != nil {
		t.Fatal(err)
	}
	if f.creates != 1 {
		t.Fatalf("creates=%d, want one session", f.creates)
	}
}

func TestContextUsageRotatesWithSameRuntimeSpecAndCompletes(t *testing.T) {
	f := completingRuntimeFake()
	f.live = map[string]bool{"session": true}
	f.result = assistantUsage(8, 2, 1, 1)
	f.rotationMessages = []opencode.Message{assistantUsage(1, 1, 0, 0)}
	c := &controlFake{}
	e := testEngine(t, f, c, openTestJournal(t))
	e.Limits = withLimit(t, e.Limits, "runner_context_max_tokens", 10)
	claim := testClaim()
	claim.Goal = "finish the important goal"
	if err := e.Process(testContext(t), claim); err != nil {
		t.Fatal(err)
	}
	if f.creates != 2 || f.terminates != 2 {
		t.Fatalf("creates=%d terminates=%d", f.creates, f.terminates)
	}
	if len(f.createdSpecs) != 2 || f.createdSpecs[0].Agent != f.createdSpecs[1].Agent || f.createdSpecs[0].Model != f.createdSpecs[1].Model || f.createdSpecs[0].Workspace != f.createdSpecs[1].Workspace || f.createdSpecs[0].RunID != f.createdSpecs[1].RunID || f.createdSpecs[0].AttemptID != f.createdSpecs[1].AttemptID || f.createdSpecs[0].Fence != f.createdSpecs[1].Fence {
		t.Fatalf("replacement spec widened or changed: %+v", f.createdSpecs)
	}
	if live := f.liveAtBoundary; len(live) != 1 || live[0] != "session-2" {
		t.Fatalf("live sessions=%v, want replacement only", live)
	}
	if !strings.Contains(f.createdSpecs[1].Prompt, "summary from prior session") || !strings.Contains(f.createdSpecs[1].Prompt, claim.Goal) {
		t.Fatalf("seed prompt=%q", f.createdSpecs[1].Prompt)
	}
	if !strings.Contains(kinds(c), "session_rotated") {
		t.Fatalf("rotation observation missing: %s", kinds(c))
	}
}

func TestRealFlatMessagesDriveRotationAndSummary(t *testing.T) {
	var messages []opencode.Message
	if err := json.Unmarshal(realMessagesJSON, &messages); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 5 || messages[0].Type != "user" || messages[0].Text == "" || len(messages[1].Parts) != 2 {
		t.Fatalf("flat messages did not decode: %+v", messages)
	}
	e := &Engine{Limits: withLimit(t, limits.Defaults(), "runner_context_max_tokens", 1000), Runtime: &runtimeFake{}, Routes: map[string]Route{"profile": {Model: "cliproxyapi/gpt-6.1-sol"}}}
	claim := testClaim()
	if !e.contextExceeded(context.Background(), claim, messages) {
		t.Fatal("flat assistant usage did not exceed context budget")
	}
	summary := rotationSummary(messages)
	if !strings.Contains(summary, "The workspace report is ready.") || !strings.Contains(summary, "Continue with the report.") {
		t.Fatalf("flat rotation summary=%q", summary)
	}

	f := completingRuntimeFake()
	f.messages = messages
	f.rotationMessages = []opencode.Message{messages[len(messages)-1]}
	c := &controlFake{}
	j := openTestJournal(t)
	e = testEngine(t, f, c, j)
	e.Limits = withLimit(t, e.Limits, "runner_context_max_tokens", 1000)
	if err := e.Process(testContext(t), claim); err != nil {
		t.Fatal(err)
	}
	if f.creates != 2 || f.terminates != 2 {
		t.Fatalf("flat rotation lifecycle creates=%d terminates=%d", f.creates, f.terminates)
	}
	if !strings.Contains(f.createdSpecs[1].Prompt, "The workspace report is ready.") || !strings.Contains(f.createdSpecs[1].Prompt, "Please inspect the workspace") {
		t.Fatalf("flat rotation prompt=%q", f.createdSpecs[1].Prompt)
	}
}

func TestContextExceededUsesModelWindowRatioAndCaps(t *testing.T) {
	var catalog struct {
		Data []opencode.Model `json:"data"`
	}
	if err := json.Unmarshal(realModelsJSON, &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Data) == 0 || catalog.Data[0].Limit == nil || catalog.Data[0].Limit.Context != 1050000 {
		t.Fatalf("catalog=%+v", catalog)
	}
	claim := testClaim()
	engine := &Engine{ContextWindowRatio: 0.5, Runtime: &runtimeFake{contextWindow: catalog.Data[0].Limit.Context}, Routes: map[string]Route{"profile": {Model: "cliproxyapi/gpt-6.1-sol"}}}
	if engine.contextExceeded(context.Background(), claim, []opencode.Message{assistantUsage(524999, 0, 0, 0)}) {
		t.Fatal("usage below 525000 exceeded")
	}
	if !engine.contextExceeded(context.Background(), claim, []opencode.Message{assistantUsage(525001, 0, 0, 0)}) {
		t.Fatal("usage above 525000 did not exceed")
	}
	engine.ContextWindowRatio = 0.25
	if engine.contextExceeded(context.Background(), claim, []opencode.Message{assistantUsage(262499, 0, 0, 0)}) {
		t.Fatal("quarter-ratio usage below threshold exceeded")
	}
	if !engine.contextExceeded(context.Background(), claim, []opencode.Message{assistantUsage(262501, 0, 0, 0)}) {
		t.Fatal("quarter-ratio usage above threshold did not exceed")
	}
	engine.ContextWindowRatio = 0.5
	engine.Limits = withLimit(t, engine.Limits, "runner_context_max_tokens", 100)
	if engine.contextExceeded(context.Background(), claim, []opencode.Message{assistantUsage(101, 0, 0, 0)}) != true {
		t.Fatal("absolute cap did not lower threshold")
	}
	claim.Budget.MaxContextTokens = 50
	if engine.contextExceeded(context.Background(), claim, []opencode.Message{assistantUsage(51, 0, 0, 0)}) != true {
		t.Fatal("claim cap did not lower threshold")
	}
	if engine.contextExceeded(context.Background(), claim, []opencode.Message{assistantUsage(49, 0, 0, 0)}) {
		t.Fatal("caps raised threshold unexpectedly")
	}
}

func TestContextWindowUnavailableDisablesRotationAndCachesFailure(t *testing.T) {
	f := &runtimeFake{contextWindowErr: errors.New("model has no limit")}
	e := &Engine{Runtime: f, Routes: map[string]Route{"profile": {Model: "cliproxyapi/no-limit"}}, ContextWindowRatio: 0.5}
	c := testClaim()
	msgs := []opencode.Message{assistantUsage(9999999, 0, 0, 0)}
	if e.contextExceeded(context.Background(), c, msgs) || e.contextExceeded(context.Background(), c, msgs) {
		t.Fatal("unavailable window caused rotation")
	}
	if got := atomic.LoadInt32(&f.contextWindowCalls); got != 1 {
		t.Fatalf("window calls=%d, want one cached failure", got)
	}
}

func liveSessions(f *runtimeFake) []string {
	var out []string
	for id, live := range f.live {
		if live {
			out = append(out, id)
		}
	}
	return out
}

func seedRotation(t *testing.T, j *Journal, phase, summary, old, replacement string) contracts.JobClaim {
	t.Helper()
	c := testClaim()
	spec := RuntimeSpec{RunID: c.RunID, AttemptID: c.AttemptID, Fence: "1", Prompt: buildPrompt(c), Agent: c.Agent, Model: "model"}
	if _, err := j.SaveClaim(context.Background(), c, spec, "claimed"); err != nil {
		t.Fatal(err)
	}
	if err := j.SetSession(context.Background(), c.RunID, c.AttemptID, c.Fence, old, "prompt_sent"); err != nil {
		t.Fatal(err)
	}
	if err := j.BeginRotation(context.Background(), c.RunID, c.AttemptID, c.Fence, old, summary, 1, 0); err != nil {
		t.Fatal(err)
	}
	if phase != "rotating" {
		if replacement != "" {
			if err := j.SetRotationSession(context.Background(), c.RunID, c.AttemptID, c.Fence, replacement, phase); err != nil {
				t.Fatal(err)
			}
		} else if err := j.SetPhase(context.Background(), c.RunID, c.AttemptID, c.Fence, phase); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestRotationRecoveryFromRotatingSummaryKeepsOneLiveSession(t *testing.T) {
	f := completingRuntimeFake()
	f.creates = 1
	f.live = map[string]bool{"session": true}
	f.rotationMessages = []opencode.Message{assistantUsage(1, 1, 0, 0)}
	j := openTestJournal(t)
	c := seedRotation(t, j, "rotating", "durable summary", "session", "")
	if err := testEngine(t, f, &controlFake{}, j).Process(testContext(t), c); err != nil {
		t.Fatal(err)
	}
	if got := f.liveAtBoundary; len(got) != 1 || got[0] != "session-2" {
		t.Fatalf("live sessions=%v", got)
	}
	e, _, _ := j.Entry(context.Background(), c.RunID)
	if e.RotationSummary != "durable summary" {
		t.Fatalf("summary=%q", e.RotationSummary)
	}
}

func TestRotationRecoveryFromCreateAttemptedMarksUnknownWithoutSecondCreate(t *testing.T) {
	f := completingRuntimeFake()
	f.live = map[string]bool{"session": true}
	j := openTestJournal(t)
	c := seedRotation(t, j, "rotation_create_attempted", "durable summary", "session", "")
	e := testEngine(t, f, &controlFake{}, j)
	if err := e.Process(testContext(t), c); !errors.Is(err, ErrOutcomePending) {
		t.Fatalf("error=%v, want fenced recovery", err)
	}
	if f.creates != 0 {
		t.Fatalf("recovery created a second replacement: %d", f.creates)
	}
	if got := liveSessions(f); len(got) != 1 || got[0] != "session" {
		t.Fatalf("live sessions=%v", got)
	}
}

func TestRotationRecoveryFromCreatedAbortsOldAndCompletes(t *testing.T) {
	f := completingRuntimeFake()
	f.live = map[string]bool{"session": true, "session-2": true}
	f.rotationMessages = []opencode.Message{assistantUsage(1, 1, 0, 0)}
	j := openTestJournal(t)
	c := seedRotation(t, j, "rotation_created", "durable summary", "session", "session-2")
	if err := testEngine(t, f, &controlFake{}, j).Process(testContext(t), c); err != nil {
		t.Fatal(err)
	}
	if got := f.liveAtBoundary; len(got) != 1 || got[0] != "session-2" {
		t.Fatalf("live sessions=%v", got)
	}
}

func TestRotationRecoveryFromPromptSentCompletesWithOneLiveSession(t *testing.T) {
	f := completingRuntimeFake()
	f.live = map[string]bool{"session-2": true}
	f.rotationMessages = []opencode.Message{assistantUsage(1, 1, 0, 0)}
	j := openTestJournal(t)
	c := seedRotation(t, j, "prompt_sent", "durable summary", "session", "session-2")
	initial := liveSessions(f)
	if err := testEngine(t, f, &controlFake{}, j).Process(testContext(t), c); err != nil {
		t.Fatal(err)
	}
	if got := initial; len(got) != 1 || got[0] != "session-2" {
		t.Fatalf("live sessions=%v", got)
	}
}

func TestRotationLimitTerminatesWithProofWithoutCreating(t *testing.T) {
	f := completingRuntimeFake()
	f.live = map[string]bool{"session": true}
	f.result = assistantUsage(20, 0, 0, 0)
	cntl := &controlFake{}
	j := openTestJournal(t)
	c := testClaim()
	c.Budget.MaxContextTokens = 10
	if _, err := j.SaveClaim(context.Background(), c, RuntimeSpec{RunID: c.RunID, AttemptID: c.AttemptID, Fence: "1", Prompt: buildPrompt(c)}, "claimed"); err != nil {
		t.Fatal(err)
	}
	if err := j.SetSession(context.Background(), c.RunID, c.AttemptID, c.Fence, "session", "prompt_sent"); err != nil {
		t.Fatal(err)
	}
	if err := j.BeginRotation(context.Background(), c.RunID, c.AttemptID, c.Fence, "session", "already rotated", 1, 0); err != nil {
		t.Fatal(err)
	}
	e := testEngine(t, f, cntl, j)
	e.Limits = withLimit(t, e.Limits, "runner_max_rotations", 1)
	if err := e.monitor(testContext(t), c, RuntimeBinding{SessionID: "session"}); err != nil {
		t.Fatal(err)
	}
	last := cntl.observations[len(cntl.observations)-1]
	if last.TerminationProof == nil || f.creates != 0 {
		t.Fatalf("proof=%+v creates=%d", last.TerminationProof, f.creates)
	}
}

func TestWaitingQuestionOverBudgetDoesNotRotate(t *testing.T) {
	f := completingRuntimeFake()
	f.done = false
	f.live = map[string]bool{"session": true}
	f.messages = []opencode.Message{assistantUsage(20, 0, 0, 0)}
	f.pendingForms = []opencode.FormRequest{{ID: "q", Title: "question"}}
	cntl := &controlFake{}
	reported := make(chan struct{})
	cntl.onObserve = func(o contracts.RunnerObservation) {
		if o.Kind == "worker_question" {
			close(reported)
		}
	}
	e := testEngine(t, f, cntl, openTestJournal(t))
	e.Limits = withLimit(t, e.Limits, "runner_context_max_tokens", 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-reported; cancel() }()
	if err := e.Process(ctx, testClaim()); err == nil {
		t.Fatal("waiting run completed")
	}
	if f.creates != 1 || len(liveSessions(f)) != 1 {
		t.Fatalf("creates=%d live=%v", f.creates, liveSessions(f))
	}
}

func TestWaitingPermissionOverBudgetDoesNotRotate(t *testing.T) {
	f := completingRuntimeFake()
	f.done = false
	f.live = map[string]bool{"session": true}
	f.messages = []opencode.Message{assistantUsage(20, 0, 0, 0)}
	f.pendingPermissions = []opencode.PermissionRequest{{ID: "p", Action: "write"}}
	cntl := &controlFake{}
	reported := make(chan struct{})
	cntl.onObserve = func(o contracts.RunnerObservation) {
		if o.Kind == "permission_requested" {
			close(reported)
		}
	}
	e := testEngine(t, f, cntl, openTestJournal(t))
	e.Limits = withLimit(t, e.Limits, "runner_context_max_tokens", 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-reported; cancel() }()
	if err := e.Process(ctx, testClaim()); err == nil {
		t.Fatal("waiting run completed")
	}
	if f.creates != 1 || len(liveSessions(f)) != 1 {
		t.Fatalf("creates=%d live=%v", f.creates, liveSessions(f))
	}
}

type failingCreateRuntime struct {
	runtimeFake
	err error
}

func (f *failingCreateRuntime) Create(context.Context, RuntimeSpec) (RuntimeBinding, error) {
	f.creates++
	return RuntimeBinding{}, f.err
}

func kinds(c *controlFake) string {
	var out []string
	for _, o := range c.observations {
		out = append(out, o.Kind)
	}
	return strings.Join(out, ",")
}

func testEngine(t *testing.T, f *runtimeFake, c *controlFake, j *Journal) *Engine {
	t.Helper()
	return &Engine{Control: c, Runtime: f, Journal: j, Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
}

func completingRuntimeFake() *runtimeFake {
	f := &runtimeFake{done: true}
	f.result.Info.Role = "assistant"
	f.result.Info.Time.Completed = 1
	f.result.Info.Finish = "stop"
	return f
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func seedRuntimePhase(t *testing.T, j *Journal, phase string) contracts.JobClaim {
	t.Helper()
	claim := testClaim()
	spec := RuntimeSpec{RunID: claim.RunID, AttemptID: claim.AttemptID, Fence: "1", Prompt: buildPrompt(claim)}
	if _, err := j.SaveClaim(context.Background(), claim, spec, "claimed"); err != nil {
		t.Fatal(err)
	}
	if err := j.SetSession(context.Background(), claim.RunID, claim.AttemptID, claim.Fence, "session", "bound"); err != nil {
		t.Fatal(err)
	}
	if phase != "bound" {
		if err := j.SetPhase(context.Background(), claim.RunID, claim.AttemptID, claim.Fence, phase); err != nil {
			t.Fatal(err)
		}
	}
	return claim
}

// Catches the old missing-Prompt path: a successful dispatch must prompt before monitoring.
func TestRuntimeProcessPromptsBeforeMonitoring(t *testing.T) {
	f := completingRuntimeFake()
	c := &controlFake{}
	j := openTestJournal(t)
	e := testEngine(t, f, c, j)
	claim := testClaim()
	claim.Goal = "do not log this prompt"
	if err := e.Process(testContext(t), claim); err != nil {
		t.Fatal(err)
	}
	wantPrompt := buildPrompt(claim)
	if strings.Join(f.calls, ",") != "Create,Prompt,Messages" || f.prompts != 1 || f.promptText != wantPrompt || f.promptBinding.SessionID != "session" {
		t.Fatalf("runtime calls=%v prompts=%d text=%q binding=%+v", f.calls, f.prompts, f.promptText, f.promptBinding)
	}
}

// Catches replay of a failed prompt: the session exists but the prompt outcome is fenced unknown.
func TestRuntimePromptErrorIsUnknownAndNotMonitored(t *testing.T) {
	f := &runtimeFake{promptErr: errors.New("request failed")}
	c := &controlFake{}
	j := openTestJournal(t)
	e := testEngine(t, f, c, j)
	if err := e.Process(testContext(t), testClaim()); !errors.Is(err, ErrOutcomePending) {
		t.Fatalf("error=%v, want ErrOutcomePending", err)
	}
	if f.prompts != 1 || len(f.messageBindings) != 0 || kinds(c) != "dispatch_started,dispatch_bound,effect_unknown" {
		t.Fatalf("prompts=%d message polls=%d observations=%s", f.prompts, len(f.messageBindings), kinds(c))
	}
}

// Catches restart after binding but before the prompt-attempt journal write.
func TestRuntimeRecoveryFromBoundSendsPrompt(t *testing.T) {
	f := completingRuntimeFake()
	c := &controlFake{}
	j := openTestJournal(t)
	e := testEngine(t, f, c, j)
	if err := e.Process(testContext(t), seedRuntimePhase(t, j, "bound")); err != nil {
		t.Fatal(err)
	}
	if f.prompts != 1 || strings.Join(f.calls, ",") != "Prompt,Messages" {
		t.Fatalf("runtime calls=%v prompts=%d", f.calls, f.prompts)
	}
}

// Catches unsafe replay after a crash with an in-flight prompt request.
func TestRuntimeRecoveryFromPromptAttemptedDoesNotResend(t *testing.T) {
	f := &runtimeFake{}
	c := &controlFake{}
	j := openTestJournal(t)
	e := testEngine(t, f, c, j)
	if err := e.Process(testContext(t), seedRuntimePhase(t, j, "prompt_attempted")); !errors.Is(err, ErrOutcomePending) {
		t.Fatalf("error=%v, want ErrOutcomePending", err)
	}
	if f.prompts != 0 || len(f.messageBindings) != 0 {
		t.Fatalf("prompt was replayed or monitoring started: prompts=%d message polls=%d", f.prompts, len(f.messageBindings))
	}
}

// Catches unnecessary replay after the prompt was durably acknowledged as sent.
func TestRuntimeRecoveryFromPromptSentOnlyMonitors(t *testing.T) {
	f := completingRuntimeFake()
	c := &controlFake{}
	j := openTestJournal(t)
	e := testEngine(t, f, c, j)
	if err := e.Process(testContext(t), seedRuntimePhase(t, j, "prompt_sent")); err != nil {
		t.Fatal(err)
	}
	if f.prompts != 0 || strings.Join(f.calls, ",") != "Messages" {
		t.Fatalf("runtime calls=%v prompts=%d", f.calls, f.prompts)
	}
}

func TestUnknownCreateOutcomeIsFencedAndNeverReplayed(t *testing.T) {
	f := &failingCreateRuntime{err: errors.New("docker timeout")}
	c := &controlFake{}
	j := openTestJournal(t)
	e := &Engine{Control: c, Runtime: f, Journal: j, Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
	if err := e.Process(context.Background(), testClaim()); !errors.Is(err, ErrOutcomePending) {
		t.Fatalf("first process error=%v, want ErrOutcomePending", err)
	}
	if got := kinds(c); got != "dispatch_started,effect_unknown" {
		t.Fatalf("observation kinds=%s", got)
	}
	last := c.observations[len(c.observations)-1]
	if len(last.ExternalEffects) != 1 || last.ExternalEffects[0].Kind != "runtime_create" || last.ExternalEffects[0].Status != "unknown" {
		t.Fatalf("effect_unknown effects=%+v", last.ExternalEffects)
	}
	if err := e.Process(context.Background(), testClaim()); !errors.Is(err, ErrOutcomePending) {
		t.Fatalf("restart process error=%v, want ErrOutcomePending", err)
	}
	if f.creates != 1 {
		t.Fatalf("unknown create was replayed: Create called %d times", f.creates)
	}
}

func TestAllowlistedCreateRejectionIsReportedAndNotReplayed(t *testing.T) {
	f := &failingCreateRuntime{err: RuntimeCreateRejectedError{Code: "session_create_rejected"}}
	c := &controlFake{}
	j := openTestJournal(t)
	e := &Engine{Control: c, Runtime: f, Journal: j, Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
	_ = e.Process(context.Background(), testClaim())
	if got := kinds(c); got != "dispatch_started,create_rejected" {
		t.Fatalf("observation kinds=%s", got)
	}
	if rej := c.observations[len(c.observations)-1].CreateRejection; rej == nil || rej.Code != "session_create_rejected" {
		t.Fatalf("create rejection=%+v", rej)
	}
	_ = e.Process(context.Background(), testClaim())
	if f.creates != 1 {
		t.Fatalf("rejected create was replayed: Create called %d times", f.creates)
	}
}

func TestServerStopAbortsAndConfirmsAfterContainerRemoval(t *testing.T) {
	f := &runtimeFake{}
	c := &stoppingControl{}
	j := openTestJournal(t)
	e := &Engine{Control: c, Runtime: f, Journal: j, Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
	if err := e.Process(context.Background(), testClaim()); err != nil {
		t.Fatal(err)
	}
	if got := kinds(&c.controlFake); got != "dispatch_started,dispatch_bound,stop_confirmed" {
		t.Fatalf("observation kinds=%s", got)
	}
	if f.aborts != 1 || f.terminates != 1 {
		t.Fatalf("aborts=%d terminates=%d", f.aborts, f.terminates)
	}
}

type stoppingControl struct{ controlFake }

func (*stoppingControl) Control(context.Context, string) (contracts.RunControl, error) {
	return contracts.RunControl{RunID: "run", DesiredControl: "stop"}, nil
}

func openTestJournal(t *testing.T) *Journal {
	t.Helper()
	j, err := OpenJournal(context.Background(), t.TempDir()+"/journal.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func TestToolEvidenceClassifiesCallsAndStaysUnverified(t *testing.T) {
	var m opencode.Message
	m.Info.ID = "msg"
	m.Parts = []map[string]any{
		{"type": "text", "text": "ignored"},
		{"type": "tool", "tool": "bash", "callID": "c1", "state": map[string]any{"status": "completed", "title": "ls"}},
		{"type": "tool", "tool": "edit", "callID": "c2", "state": map[string]any{"status": "error"}},
		{"type": "tool", "tool": "custom_mcp", "callID": "c3"},
		{"type": "tool", "tool": "no_call_id"},
	}
	got := toolEvidence("sess", m)
	if len(got) != 3 {
		t.Fatalf("evidence=%+v, want 3 tool entries", got)
	}
	for i, kind := range []string{"command", "file_change", "mcp_tool"} {
		if got[i].Kind != kind || got[i].Verified || got[i].Source == "" {
			t.Fatalf("evidence[%d]=%+v, want kind %s unverified with source", i, got[i], kind)
		}
	}
}

func TestPendingPermissionIsReportedWithoutLocalReply(t *testing.T) {
	f := completingRuntimeFake()
	f.done = false
	f.pendingPermissions = []opencode.PermissionRequest{{ID: "p1", Action: "write", Resources: []string{"x"}}}
	c := &controlFake{}
	j := openTestJournal(t)
	e := testEngine(t, f, c, j)
	e.Control = struct {
		*controlFake
		*authorizationFake
	}{c, &authorizationFake{decision: "once", request: "p1"}}
	if err := e.Process(testContext(t), testClaim()); err != nil {
		t.Fatal(err)
	}
	if f.prompts != 1 || len(f.permissionsReplied) != 1 || kinds(c) != "dispatch_started,dispatch_bound,permission_requested,result,runtime_terminated" {
		t.Fatalf("prompts=%d observations=%s", f.prompts, kinds(c))
	}
}

type authorizationFake struct {
	calls    int
	decision string
	request  string
}

func (f *authorizationFake) RuntimeAuthorization(_ context.Context, runID, _ string, fence uint64) (*contracts.RuntimeAuthorization, error) {
	f.calls++
	if f.decision == "" || f.calls == 1 {
		return nil, nil
	}
	canonical, _ := json.Marshal(map[string]any{"run_id": runID, "request_id": f.request, "action": "", "resources": []string{}, "question": "What?"})
	return &contracts.RuntimeAuthorization{EntryID: "accepted-answer", QuestionID: "server-question", RunID: runID, Fence: fence, ActionDigest: fmt.Sprintf("%x", sha256.Sum256(canonical)), RequestID: f.request, Decision: f.decision, Message: "answer"}, nil
}

func (f *controlFake) AcknowledgeEntry(context.Context, string, contracts.EntryDelivery) error {
	return nil
}

func TestWorkerQuestionAnswerUsesSameSessionFormReply(t *testing.T) {
	f := completingRuntimeFake()
	f.done = false
	f.pendingForms = []opencode.FormRequest{{ID: "form-1", Title: "Questions", Fields: []map[string]any{{"key": "real-key", "description": "What?"}}}}
	c := &controlFake{}
	j := openTestJournal(t)
	claim := testClaim()
	e := testEngine(t, f, c, j)
	auth := &authorizationFake{request: "form-1", decision: "answer"}
	e.Control = struct {
		*controlFake
		*authorizationFake
	}{c, auth}
	if err := e.Process(testContext(t), claim); err != nil {
		t.Fatal(err)
	}
	f.result.Info.Role = "assistant"
	f.result.Info.Time.Completed = 1
	f.result.Info.Finish = "stop"
	if len(f.formsReplied) != 1 || f.formsReplied[0] != "form-1" || f.formAnswers[0]["real-key"] != "answer" {
		t.Fatalf("form replies=%v answers=%v", f.formsReplied, f.formAnswers)
	}
}

func TestBuildPromptIsStableForAuthorizationBoundary(t *testing.T) {
	if !strings.Contains(buildPrompt(testClaim()), "assigned goal") {
		t.Fatal("prompt boundary changed")
	}
}
