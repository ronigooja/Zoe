package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/contracts"
	"github.com/ronigooja/Zoe/internal/agents/opencode"
	"github.com/ronigooja/Zoe/internal/logging"
	"github.com/ronigooja/Zoe/internal/modelmonitor/diagnostics"
)

func TestObservationLossDiagnostics(t *testing.T) {
	diagnostics.Flush()
	var output bytes.Buffer
	old, level := log.Writer(), logging.CurrentLevel()
	log.SetOutput(&output)
	logging.SetLevel(logging.Info)
	t.Cleanup(func() {
		diagnostics.Flush()
		log.SetOutput(old)
		logging.SetLevel(level)
	})
	s := &observationSender{runID: "test-run-private", seen: make(map[string]bool)}
	s.setLease(&observationLease{Boot: "boot", Generation: 1})
	ctx := context.WithValue(context.Background(), observationKey{}, s)
	observeMessages(ctx, "private-session", []opencode.Message{{Type: "assistant", Text: "private-history"}})
	observeModel(ctx, "private-session", "response", "a", "private-observation")
	observeModel(ctx, "private-session", "response", "b", "private-observation")
	recordObservationUploadFailure(ctx, s.runID, "request", &http.Response{StatusCode: 413}, nil)
	recordObservationUploadFailure(ctx, s.runID, "response", nil, context.DeadlineExceeded)
	recordObservationUploadFailure(ctx, s.runID, "gap", nil, errors.New("private-network-error"))
	diagnostics.Flush()
	for _, want := range []string{"reason=poll_baseline_unknown", "reason=upload_timeout", "reason=http_rejected", "status=413", "reason=network"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(output.String(), "private-") {
		t.Fatal("diagnostics exposed raw identifiers, errors, or payloads")
	}
}

func TestModelObservationRedactionAndBound(t *testing.T) {
	text, truncated := redactObservation("Bearer abc123 password=hunter2 known-secret "+strings.Repeat("x", 9000), []string{"known-secret"})
	if truncated || !strings.Contains(text, strings.Repeat("x", 9000)) || strings.Contains(text, "abc123") || strings.Contains(text, "hunter2") || strings.Contains(text, "known-secret") {
		t.Fatal("redaction or bound failed")
	}
}

func TestFreshWorkerPromptExcludesInheritedContext(t *testing.T) {
	if !freshWorkerPrompt(contracts.JobClaim{Goal: "goal", Instructions: []string{"instruction"}}) {
		t.Fatal("fresh work with standing instructions was not recognized")
	}
	for _, claim := range []contracts.JobClaim{
		{RuntimeSessionID: "previous"}, {ResumeQuestion: "question"}, {ResumeAnswer: "answer"},
		{PriorContexts: []contracts.TaskPriorContext{{TaskID: "earlier"}}},
		{Entries: []contracts.RunEntry{{ID: "entry"}}},
	} {
		if freshWorkerPrompt(claim) {
			t.Fatal("classified inherited context as fresh")
		}
	}
}

func TestModelObservationDedupAndToolBoundary(t *testing.T) {
	s := &observationSender{seen: make(map[string]bool)}
	s.setLease(&observationLease{Boot: "boot", Generation: 1})
	ctx := context.WithValue(context.Background(), observationKey{}, s)
	observeMessages(ctx, "session", nil)
	m := opencode.Message{ID: "message", Type: "assistant", Parts: []map[string]any{{"type": "tool", "tool": "read", "input": "secret input", "output": "secret output"}}}
	m.Time.Created = time.Now().Add(time.Second).UnixMilli()
	observeMessages(ctx, "session", []opencode.Message{m, m})
	if len(s.queue) != 1 {
		t.Fatalf("got %d observations", len(s.queue))
	}
	item := s.queue[0]
	s.queue = s.queue[1:]
	if item.typ != "tool_call" || item.text != "read" {
		t.Fatalf("unexpected tool observation: %+v", item)
	}
	s.setLease(&observationLease{Boot: "boot", Generation: 2})
	observeMessages(ctx, "session", []opencode.Message{m})
	if len(s.queue) != 0 {
		t.Fatal("new subscription replayed an old observation")
	}
}

func TestRotationObservationContextAndContentFallback(t *testing.T) {
	s := &observationSender{seen: make(map[string]bool)}
	s.setLease(&observationLease{Boot: "boot", Generation: 1})
	ctx := context.WithValue(context.Background(), observationKey{}, s)
	ctx = context.WithValue(ctx, rotationObservationKey{}, true)
	observeNewSessionPrompt(ctx, "rotation-session", "prompt", "summary prompt")
	observeMessages(ctx, "rotation-session", nil)
	m := opencode.Message{ID: "reply", Type: "assistant", Content: []map[string]any{{"type": "text", "text": "summary reply"}}}
	m.Time.Created = time.Now().Add(time.Second).UnixMilli()
	observeMessages(ctx, "rotation-session", []opencode.Message{m})
	for _, want := range []string{"request", "response"} {
		item := s.queue[0]
		s.queue = s.queue[1:]
		if item.source != "worker_rotation" || item.typ != want || item.conversationStart != (want == "request") {
			t.Fatalf("unexpected event: %+v", item)
		}
	}
}

func TestPollingBaselinesPreventHistoryReplay(t *testing.T) {
	s := &observationSender{seen: make(map[string]bool)}
	ctx := context.WithValue(context.Background(), observationKey{}, s)
	old := opencode.Message{ID: "old", Type: "assistant", Text: "private history"}
	old.Time.Created = time.Now().Add(-time.Hour).UnixMilli()
	observeMessages(ctx, "session", []opencode.Message{old})
	s.setLease(&observationLease{Boot: "boot", Generation: 1})
	observeMessages(ctx, "session", []opencode.Message{old})
	old.Text = "changed historical message"
	observeMessages(ctx, "session", []opencode.Message{old})
	s.setLease(&observationLease{Boot: "boot", Generation: 2})
	observeMessages(ctx, "session", []opencode.Message{old})
	observeMessages(ctx, "session", []opencode.Message{old})
	if len(s.queue) != 0 {
		t.Fatal("historical message replayed")
	}
	if gap := s.gaps[observationGap{source: "worker", reason: pollBaselineUnknown}]; !sameLease(gap, s.lease) {
		t.Fatal("baseline loss not signalled")
	}
}

func TestEmptyFirstPollDoesNotReportUncertainty(t *testing.T) {
	s := &observationSender{}
	s.setLease(&observationLease{Boot: "boot", Generation: 1})
	ctx := context.WithValue(context.Background(), observationKey{}, s)
	observeMessages(ctx, "empty", nil)
	observeMessages(ctx, "user-only", []opencode.Message{{ID: "user", Type: "user"}})
	if len(s.gaps) != 0 || len(s.baselines) != 2 {
		t.Fatalf("empty assistant baselines: %d gaps, %d baselines", len(s.gaps), len(s.baselines))
	}
}

func TestFreshInitialPromptAndFirstPollShareAdmission(t *testing.T) {
	for _, change := range []string{"none", "boot", "generation"} {
		t.Run(change, func(t *testing.T) {
			s := &observationSender{}
			lease := &observationLease{Boot: "boot", Generation: 1}
			s.setLease(lease)
			ctx := context.WithValue(context.Background(), observationKey{}, s)
			observeFreshInitialPrompt(ctx, lease, "session", "prompt")
			if change == "boot" {
				s.setLease(&observationLease{Boot: "new", Generation: 1})
			} else if change == "generation" {
				s.setLease(&observationLease{Boot: "boot", Generation: 2})
			}
			observeMessages(ctx, "session", []opencode.Message{{ID: "first", Type: "assistant", Text: "immediate reply"}})
			if len(s.queue) == 0 || s.queue[0].typ != "request" || !s.queue[0].conversationStart {
				t.Fatal("fresh request was not marked")
			}
			if change == "none" {
				if len(s.queue) != 2 || s.queue[1].text != "immediate reply" || len(s.gaps) != 0 {
					t.Fatal("fresh first reply was omitted or marked uncertain")
				}
			} else if len(s.queue) != 1 || !sameLease(s.gaps[observationGap{source: "worker", reason: pollBaselineUnknown}], s.lease) {
				t.Fatal("new admission inherited a fresh baseline or replayed an earlier response")
			}
		})
	}
}

func TestFreshPromptDoesNotTransferStaleAdmission(t *testing.T) {
	s := &observationSender{}
	old := &observationLease{Boot: "boot", Generation: 1}
	s.setLease(&observationLease{Boot: "boot", Generation: 2})
	ctx := context.WithValue(context.Background(), observationKey{}, s)
	observeFreshInitialPrompt(ctx, old, "session", "prompt")
	if len(s.baselines) != 0 || len(s.queue) != 0 {
		t.Fatal("stale admission established a fresh baseline")
	}
}

type admissionRuntime struct {
	*runtimeFake
	onPrompt func(context.Context, RuntimeBinding)
}

func (r admissionRuntime) Prompt(ctx context.Context, b RuntimeBinding, prompt string) error {
	r.onPrompt(ctx, b)
	return r.runtimeFake.Prompt(ctx, b, prompt)
}

func TestWorkerWaitsForAdmissionBeforePrompt(t *testing.T) {
	for _, available := range []bool{true, false} {
		t.Run(fmt.Sprint(available), func(t *testing.T) {
			var bound, checked atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/runner/v1/runs/run/dispatch-authorization":
					fmt.Fprint(w, `{"allowed":true}`)
				case "/runner/v1/runs/run/observations":
					var o contracts.RunnerObservation
					if err := json.NewDecoder(r.Body).Decode(&o); err != nil {
						t.Error(err)
					}
					if o.Kind == "dispatch_bound" {
						bound.Store(true)
					}
					w.WriteHeader(http.StatusNoContent)
				case "/runner/v1/runs/run/model-observation":
					if r.Method == http.MethodGet {
						if !bound.Load() {
							t.Error("fresh admission checked before runtime binding")
						}
						checked.Store(true)
						if !available {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						fmt.Fprint(w, `{"boot":"boot","generation":1,"conversation_metadata":true}`)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case "/runner/v1/runs/run/budget/reservations/runtime-initial-prompt/settlement":
					fmt.Fprint(w, `{}`)
				case "/runner/v1/runs/run/prompt-delivery":
					if !bound.Load() {
						t.Error("prompt delivery checkpoint preceded runtime binding")
					}
					w.WriteHeader(http.StatusNoContent)
				case "/runner/v1/runs/run":
					fmt.Fprint(w, `{}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client, err := NewControlClient(server.URL, "token", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			f := &runtimeFake{done: true}
			f.result.Info.Role = "assistant"
			f.result.Info.Time.Completed = 1
			f.result.Info.Finish = "stop"
			runtime := admissionRuntime{runtimeFake: f, onPrompt: func(ctx context.Context, b RuntimeBinding) {
				if !checked.Load() {
					t.Error("prompt preceded admission check")
				}
				s := ctx.Value(observationKey{}).(*observationSender)
				s.mu.Lock()
				defer s.mu.Unlock()
				baseline, ok := s.baselines[b.SessionID]
				if ok != available || (ok && (!baseline.fresh || baseline.boot != "boot" || baseline.generation != 1)) {
					t.Errorf("pre-prompt baseline=%+v; available=%v", baseline, available)
				}
			}}
			e := &Engine{Control: client, Runtime: runtime, Journal: openTestJournal(t), Routes: map[string]Route{"profile": {ProfileID: "profile", Harness: "opencode", IsolationPolicy: OpenCodeWorkspaceWritePolicy, Model: "model"}}, PollInterval: time.Millisecond}
			if err := e.Process(t.Context(), testClaim()); err != nil || f.prompts != 1 || f.terminates != 1 {
				t.Fatalf("runtime prompts=%d terminations=%d error=%v", f.prompts, f.terminates, err)
			}
		})
	}
}

func TestGapRetryAndGenerationFence(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["source"] != "worker_rotation" || body["reason"] != pollBaselineUnknown {
			t.Errorf("invalid scoped gap: %v", body)
		}
		attempts++
		if attempts == 1 {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(204)
		}
	}))
	defer server.Close()
	c, err := NewControlClient(server.URL, "token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	s := &observationSender{}
	lease := &observationLease{Boot: "boot", Generation: 1, SupportsScopedGaps: true, expires: time.Now().Add(time.Minute)}
	s.setLease(lease)
	key := observationGap{source: "worker_rotation", reason: pollBaselineUnknown}
	s.recordGapLocked(lease, key.source, key.reason)
	claim := contracts.JobClaim{RunID: "r", AttemptID: "a", Fence: 1}
	s.flushGap(context.Background(), c, claim, "/gap")
	if s.gaps[key] == nil {
		t.Fatal("failed gap lost")
	}
	s.flushGap(context.Background(), c, claim, "/gap")
	if s.gaps[key] != nil || attempts != 2 {
		t.Fatal("gap not retried")
	}
	s.recordGapLocked(lease, key.source, key.reason)
	s.setLease(&observationLease{Boot: "boot", Generation: 2, expires: time.Now().Add(time.Minute)})
	s.flushGap(context.Background(), c, claim, "/gap")
	if attempts != 2 || s.gaps[key] != nil {
		t.Fatal("stale gap retried")
	}
}

func TestGapRemainsCompatibleWithOlderPeer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if _, ok := body["reason"]; ok || body["source"] != "worker" {
			t.Errorf("invalid legacy gap: %v", body)
		}
		w.WriteHeader(204)
	}))
	defer server.Close()
	c, err := NewControlClient(server.URL, "token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	s := &observationSender{}
	lease := &observationLease{Boot: "boot", Generation: 1}
	s.setLease(lease)
	s.recordGapLocked(lease, "worker", observationUploadLoss)
	s.flushGap(context.Background(), c, contracts.JobClaim{RunID: "r", AttemptID: "a", Fence: 1}, "/gap")
	if len(s.gaps) != 0 {
		t.Fatal("legacy peer did not acknowledge gap")
	}
}

func TestObservationQueueUnboundedAndOrdered(t *testing.T) {
	s := &observationSender{}
	ctx := context.WithValue(context.Background(), observationKey{}, s)
	observeModel(ctx, "s", "response", "before", "before")
	s.setLease(&observationLease{Boot: "boot", Generation: 1})
	for i := 0; i < 5000; i++ {
		key := fmt.Sprint(i)
		observeModel(ctx, "s", "response", key, key)
	}
	if len(s.queue) != 5000 {
		t.Fatalf("got %d events", len(s.queue))
	}
	for i, item := range s.queue {
		if item.text != fmt.Sprint(i) {
			t.Fatalf("out of order at %d", i)
		}
	}
}
