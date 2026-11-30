package runner

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/ronigooja/Zoe/contracts"
	"github.com/ronigooja/Zoe/internal/agents/opencode"
)

type completionControl struct {
	appendControl
	onCompletion func(contracts.RunnerObservation) error
}

func (c *completionControl) Observe(ctx context.Context, run string, o contracts.RunnerObservation) error {
	_ = c.controlFake.Observe(ctx, run, o)
	if c.onCompletion != nil && (o.Kind == "result" || o.Kind == "runtime_terminated") {
		return c.onCompletion(o)
	}
	return nil
}

func TestRecoverStagedCompletionBeforeSteers(t *testing.T) {
	ctx := testContext(t)
	j := openTestJournal(t)
	f := completingRuntimeFake()
	f.result.Parts = []map[string]any{{"text": "original result"}}
	c := &completionControl{}
	e := testEngine(t, f, &c.controlFake, j)
	r := &appendRuntime{runtimeFake: f}
	e.Control, e.Runtime = c, r
	claim := testClaim()
	var stage stagedCompletion
	f.onTerminate = func(b RuntimeBinding) error {
		if b.SessionID != "session" || kinds(&c.controlFake) != "dispatch_started,dispatch_bound" {
			t.Fatalf("premature publication or wrong binding: %v %s", b, kinds(&c.controlFake))
		}
		var body []byte
		if err := j.db.QueryRowContext(ctx, `SELECT completion_json FROM journal_runs WHERE run_id=? AND phase='completion_staged'`, claim.RunID).Scan(&body); err != nil {
			t.Fatalf("no checkpoint before cleanup: %v", err)
		}
		if err := json.Unmarshal(body, &stage); err != nil {
			t.Fatal(err)
		}
		if !stage.Proof.RuntimeRequestsDrained || stage.Proof.CleanupComplete || stage.Proof.ResultObservationID != stage.Result.ObservationID {
			t.Fatalf("staged proof: %+v", stage.Proof)
		}
		return errors.New("cleanup acknowledgement lost")
	}
	if err := e.Process(ctx, claim); !errors.Is(err, ErrOutcomePending) {
		t.Fatalf("expected unfinished cleanup, got %v", err)
	}
	c.entries = []contracts.RunEntry{{ID: "late", Content: "Do not send after checkpoint"}}
	f.result.Parts = []map[string]any{{"text": "changed result"}}
	f.onStatus = func() { t.Fatal("staged completion polled the runtime") }
	f.formPoll = func(RuntimeBinding) ([]opencode.FormRequest, error) {
		t.Fatal("staged completion rechecked form drain")
		return nil, nil
	}
	f.onTerminate = nil
	restarted := testEngine(t, f, &c.controlFake, j)
	restarted.Control, restarted.Runtime = c, r
	if err := restarted.Reconcile(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if f.prompts != 1 || f.terminates != 2 || len(r.delivered) != 0 || kinds(&c.controlFake) != "dispatch_started,dispatch_bound,result,runtime_terminated" {
		t.Fatalf("unexpected recovery: prompts=%d terminations=%d steers=%v observations=%s", f.prompts, f.terminates, r.delivered, kinds(&c.controlFake))
	}
	result, proof := c.observations[2], c.observations[3].TerminationProof
	if !reflect.DeepEqual(result, stage.Result) || proof == nil || !proof.CleanupComplete || proof.RuntimeSessionID != result.RuntimeSessionID || proof.ResultObservationID != result.ObservationID {
		t.Fatalf("result=%+v staged=%+v proof=%+v", result, stage.Result, proof)
	}
}

func TestRecoverCompletionObservationAfterLostAcknowledgement(t *testing.T) {
	for _, kind := range []string{"result", "runtime_terminated"} {
		t.Run(kind, func(t *testing.T) {
			f := completingRuntimeFake()
			c := &completionControl{}
			j := openTestJournal(t)
			e := testEngine(t, f, &c.controlFake, j)
			e.Control = c
			lostAck := errors.New("lost acknowledgement")
			var sent contracts.RunnerObservation
			c.onCompletion = func(o contracts.RunnerObservation) error {
				if o.Kind != kind {
					return nil
				}
				sent = o
				return lostAck
			}
			claim := testClaim()
			ctx := testContext(t)
			if err := e.Process(ctx, claim); !errors.Is(err, lostAck) {
				t.Fatalf("got %v, want lost acknowledgement", err)
			}
			c.observations, c.onCompletion = nil, nil
			f.onStatus = func() { t.Fatal("queued completion polled the runtime") }
			want := "runtime_terminated"
			if kind == "result" {
				want = "result," + want
				if err := e.Reconcile(ctx, claim); err != nil {
					t.Fatal(err)
				}
			} else {
				// An accepted terminal receipt removes the run from Current, so
				// there is no claim to pass to Reconcile on restart.
				if claims, err := e.StartupCurrent(ctx, 0); err != nil || len(claims) != 0 {
					t.Fatalf("startup claims=%+v, err=%v", claims, err)
				}
			}
			if f.terminates != 1 || kinds(&c.controlFake) != want || !reflect.DeepEqual(c.observations[0], sent) {
				t.Fatalf("terminations=%d observations=%+v original=%+v", f.terminates, c.observations, sent)
			}
		})
	}
}

func TestCompletionCannotAssumeFormDrainWithoutInspector(t *testing.T) {
	f := completingRuntimeFake()
	c := &controlFake{}
	e := testEngine(t, f, c, openTestJournal(t))
	e.Runtime = struct{ Runtime }{f}
	if err := e.Process(testContext(t), testClaim()); !errors.Is(err, ErrOutcomePending) {
		t.Fatalf("completion without pending-form inspection: %v", err)
	}
	if f.terminates != 0 || kinds(c) != "dispatch_started,dispatch_bound" {
		t.Fatalf("published or interrupted without known drain: %s", kinds(c))
	}
}
