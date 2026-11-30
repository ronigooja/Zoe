package control

import (
	"testing"
	"time"

	"github.com/ronigooja/Zoe/contracts"
)

func TestPromptSnapshotIsNotDelivery(t *testing.T) {
	for _, kind := range []string{"initial", "rotation"} {
		t.Run(kind, func(t *testing.T) {
			s, closeStore := taskEntriesTestServer(t)
			defer closeStore()
			db := s.store.DB()
			if _, err := db.Exec(`INSERT INTO runs(id,task_id,attempt_id,status,fence,runner_id,authorized_device_id,command_id,goal,profile_id,harness,runtime_route_id,model_route_id,role,started_at,runtime_session_id) VALUES('run','entries-task','attempt','active',1,'runner','entries-device','cmd','goal','worker','opencode','runtime','model','worker','2026-10-24T12:00:00Z','session');
INSERT INTO task_entries(id,task_id,kind,content,author_device_id,created_at) VALUES('entry','entries-task','user_message','update','entries-device','2026-10-24T12:00:01Z');`); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			appendEntry := contracts.RunEntry{ID: "entry", Content: "update", CreatedAt: time.Now().UTC()}
			delivery := contracts.PromptDelivery{AttemptID: "attempt", Fence: 1, SessionID: "session"}
			if kind == "initial" {
				if err := saveInitialEntries(ctx, tx, "run", []contracts.RunEntry{appendEntry}); err != nil {
					t.Fatal(err)
				}
			} else {
				delivery.SnapshotID = "1"
				if _, err := tx.ExecContext(ctx, `INSERT INTO run_rotation_snapshots(run_id,snapshot_id,instructions_json) VALUES('run','1',?);
INSERT INTO runner_observations(observation_id,idempotency_key,run_id,attempt_id,fence,runner_id,kind,occurred_at,body_hash,body) VALUES('rotation','rotation','run','attempt',1,'runner','session_rotated','2026-10-24T12:00:01Z',X'00','{"runtime_session_id":"session","result":{"rotation":1}}');`, raw(contracts.RotationContext{SchemaVersion: 1, Entries: []contracts.RunEntry{appendEntry}})); err != nil {
					t.Fatal(err)
				}
			}
			assertPending := func(want int) {
				t.Helper()
				entries, err := orderedRunEntries(ctx, tx, "run", true)
				if err != nil || len(entries) != want {
					t.Fatalf("pending=%v err=%v want %d", entries, err, want)
				}
			}
			assertPending(1)
			if err := recordPromptDelivery(ctx, tx, "runner", "run", delivery); err == nil {
				t.Fatal("receipt accepted before send checkpoint")
			}
			delivery.Started = true
			if err := recordPromptDelivery(ctx, tx, "runner", "run", delivery); err != nil {
				t.Fatal(err)
			}
			assertPending(1)
			delivery.Started = false
			if err := recordPromptDelivery(ctx, tx, "runner", "run", delivery); err != nil {
				t.Fatal(err)
			}
			assertPending(0)
		})
	}
}
