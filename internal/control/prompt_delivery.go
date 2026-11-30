package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/ronigooja/Zoe/contracts"
)

func saveInitialEntries(ctx context.Context, tx *sql.Tx, runID string, entries []contracts.RunEntry) error {
	for _, e := range entries {
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_initial_entries(run_id,entry_id) VALUES(?,?)`, runID, e.ID); err != nil {
			return err
		}
	}
	return nil
}

func initialRunEntries(ctx context.Context, tx *sql.Tx, runID string, ordered []contracts.RunEntry) ([]contracts.RunEntry, error) {
	rows, err := tx.QueryContext(ctx, `SELECT entry_id FROM run_initial_entries WHERE run_id=?`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	selected := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		selected[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var entries []contracts.RunEntry
	for _, entry := range ordered {
		if selected[entry.ID] {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func (s *Server) handlePromptDelivery(w http.ResponseWriter, r *http.Request) {
	p, ok := RunnerPrincipalFromContext(r.Context())
	if !ok || !HasRunnerScope(p, "runner:control:read") {
		writeError(w, apiError(403, "forbidden", "runner lacks control scope", nil))
		return
	}
	var in contracts.PromptDelivery
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.cfg.Limits.Int64("entry_receipt_max_bytes")))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.Decode(new(any)) != io.EOF || in.AttemptID == "" || len(in.AttemptID) > 128 || in.Fence == 0 || in.SessionID == "" || len(in.SessionID) > 128 || len(in.SnapshotID) > 64 {
		writeError(w, apiError(400, "invalid_request", "bounded prompt delivery identity required", nil))
		return
	}
	ctx, runID := r.Context(), r.PathValue("run_id")
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		writeError(w, err)
		return
	}
	defer tx.Rollback()
	if err = recordPromptDelivery(ctx, tx, p.RunnerID, runID, in); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func recordPromptDelivery(ctx context.Context, tx *sql.Tx, runnerID, runID string, in contracts.PromptDelivery) error {
	var bound bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE id=? AND runner_id=? AND attempt_id=? AND fence=? AND runtime_session_id=? AND status='active' AND (?=0 OR desired_control='run'))`, runID, runnerID, in.AttemptID, in.Fence, in.SessionID, in.Started).Scan(&bound)
	if err != nil {
		return err
	}
	if !bound {
		return apiError(409, "fence_conflict", "prompt does not match the bound run", nil)
	}
	var entries []contracts.RunEntry
	kind := "initial"
	if in.SnapshotID == "" {
		var ordered []contracts.RunEntry
		ordered, err = orderedRunEntries(ctx, tx, runID, false)
		if err == nil {
			entries, err = initialRunEntries(ctx, tx, runID, ordered)
		}
	} else {
		kind = "rotation"
		var body []byte
		err = tx.QueryRowContext(ctx, `SELECT instructions_json FROM run_rotation_snapshots WHERE run_id=? AND snapshot_id=? AND EXISTS(
SELECT 1 FROM runner_observations o WHERE o.run_id=? AND o.attempt_id=? AND o.fence=? AND o.kind='session_rotated' AND json_extract(o.body,'$.runtime_session_id')=? AND CAST(json_extract(o.body,'$.result.rotation') AS TEXT)=?)`, runID, in.SnapshotID, runID, in.AttemptID, in.Fence, in.SessionID, in.SnapshotID).Scan(&body)
		if errors.Is(err, sql.ErrNoRows) {
			return apiError(409, "snapshot_conflict", "rotation prompt does not match the bound snapshot", nil)
		}
		if err == nil {
			var snapshot contracts.RotationContext
			snapshot, err = decodeRotationSnapshot(body)
			entries = snapshot.Entries
		}
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Question != nil {
			continue
		}
		if in.Started {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO run_append_outcomes(run_id,entry_id,status) VALUES(?,?,'started')`, runID, e.ID); err != nil {
				return err
			}
		} else {
			var hasStart bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM run_append_outcomes WHERE run_id=? AND entry_id=? AND status='started')`, runID, e.ID).Scan(&hasStart); err != nil {
				return err
			}
			if !hasStart {
				return apiError(409, "prompt_not_started", "prompt receipt has no send checkpoint", nil)
			}
		}
	}
	if !in.Started {
		return markRunEntries(ctx, tx, runID, kind, entries)
	}
	return nil
}
