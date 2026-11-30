package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ronigooja/Zoe/contracts"
	"github.com/ronigooja/Zoe/internal/agents/opencode"
)

type stagedCompletion struct {
	Result contracts.RunnerObservation `json:"result"`
	Proof  contracts.TerminationProof  `json:"proof"`
}

func (e *Engine) stageCompletion(ctx context.Context, c contracts.JobClaim, b RuntimeBinding, entry JournalEntry, m opencode.Message) error {
	if b.SessionID == "" || entry.Session != b.SessionID || entry.Container != "" {
		return fmt.Errorf("%w: completion runtime binding changed", ErrOutcomePending)
	}
	result := e.messageObservation(c, "result", "runtime result", entry, m)
	result.ObservationID = observationID(c.RunID, c.AttemptID, c.Fence, result.Kind, b.SessionID+"\x00"+string(result.Result))
	stage := stagedCompletion{Result: result, Proof: contracts.TerminationProof{
		Source: "runner_host_session", Method: "session_interrupted", RuntimeSessionID: b.SessionID,
		RuntimeRequestsDrained: true, ResultObservationID: result.ObservationID,
	}}
	body, err := json.Marshal(stage)
	if err != nil {
		return err
	}
	updated, err := e.Journal.db.ExecContext(ctx, `UPDATE journal_runs SET phase='completion_staged',waiting_request_id='',completion_json=?,updated_at=? WHERE run_id=? AND attempt_id=? AND fence=? AND runtime_session_id=? AND phase='prompt_sent' AND completion_json IS NULL`, body, result.OccurredAt.Format(time.RFC3339Nano), c.RunID, c.AttemptID, c.Fence, b.SessionID)
	if err := journalOneRow(updated, err); err != nil {
		return err
	}
	return e.finishCompletion(ctx, c)
}

// finishCompletion reuses the exact scoped result and drain evidence even if
// cleanup already took effect before a crash. Interrupting the same session
// again is safe; repolling its messages or sending steers is not.
func (e *Engine) finishCompletion(ctx context.Context, c contracts.JobClaim) error {
	var body []byte
	var session string
	if err := e.Journal.db.QueryRowContext(ctx, `SELECT completion_json,runtime_session_id FROM journal_runs WHERE run_id=? AND attempt_id=? AND fence=? AND phase='completion_staged'`, c.RunID, c.AttemptID, c.Fence).Scan(&body, &session); err != nil {
		return err
	}
	var stage stagedCompletion
	if err := json.Unmarshal(body, &stage); err != nil {
		return err
	}
	r, p := stage.Result, stage.Proof
	if r.RunID != c.RunID || r.AttemptID != c.AttemptID || r.Fence != c.Fence || r.Kind != "result" ||
		session == "" || r.RuntimeSessionID != session || p.RuntimeSessionID != session ||
		!p.RuntimeRequestsDrained || r.ObservationID == "" || p.ResultObservationID != r.ObservationID {
		return fmt.Errorf("%w: staged completion binding mismatch", ErrOutcomePending)
	}
	if err := e.checkInstance(ctx, c, false); err != nil {
		return err
	}
	e.settleInitialPrompt(ctx, c)
	if _, err := e.Runtime.Terminate(ctx, RuntimeBinding{SessionID: session}); err != nil {
		return fmt.Errorf("%w: %v", ErrOutcomePending, err)
	}
	const kind = "runtime_terminated"
	p.CleanupComplete = true
	p.VerifiedAt = e.now()
	proofBody, err := json.Marshal(p)
	if err != nil {
		return err
	}
	t := contracts.RunnerObservation{ObservationID: observationID(c.RunID, c.AttemptID, c.Fence, kind, r.ObservationID), RunID: c.RunID, AttemptID: c.AttemptID, Fence: c.Fence, Kind: kind,
		OccurredAt: p.VerifiedAt, RuntimeSessionID: session, Result: proofBody, TerminationProof: &p, Error: "completed"}
	if err := e.Journal.publishCompletion(ctx, r, t); err != nil {
		return err
	}
	return e.flushPending(ctx, c.RunID)
}

// publishCompletion atomically enables ordered replay and records verified
// cleanup. No stage is visible to the observation sender before this commit.
func (j *Journal) publishCompletion(ctx context.Context, result, proof contracts.RunnerObservation) error {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	updated, err := tx.ExecContext(ctx, `UPDATE journal_runs SET phase='completion_queued',completion_json=NULL,updated_at=? WHERE run_id=? AND attempt_id=? AND fence=? AND runtime_session_id=? AND phase='completion_staged'`, proof.OccurredAt.Format(time.RFC3339Nano), result.RunID, result.AttemptID, result.Fence, result.RuntimeSessionID)
	if err := journalOneRow(updated, err); err != nil {
		return err
	}
	for _, o := range []contracts.RunnerObservation{result, proof} {
		body, err := json.Marshal(o)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO journal_observations(observation_id,run_id,body,created_at) VALUES(?,?,?,?)`, o.ObservationID, o.RunID, body, o.OccurredAt.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func journalOneRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("runner journal checkpoint binding or phase mismatch")
	}
	return nil
}

// The server no longer returns a claim in Current after accepting its terminal
// observation. Replay a locally unacknowledged completion even for that case.
func (e *Engine) replayCompletedClaims(ctx context.Context, current []contracts.JobClaim) error {
	if e.Journal == nil {
		return nil
	}
	active := make(map[string]bool, len(current))
	for _, claim := range current {
		active[claim.RunID] = true
	}
	rows, err := e.Journal.db.QueryContext(ctx, `SELECT r.claim_json FROM journal_runs r WHERE r.phase='completion_queued' AND EXISTS (SELECT 1 FROM journal_observations o WHERE o.run_id=r.run_id AND o.acknowledged_at IS NULL) ORDER BY r.run_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var replay []contracts.JobClaim
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return err
		}
		var claim contracts.JobClaim
		if err := json.Unmarshal(body, &claim); err != nil {
			return err
		}
		if !active[claim.RunID] {
			replay = append(replay, claim)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, claim := range replay {
		if err := e.checkInstance(ctx, claim, false); err != nil {
			return err
		}
		if err := e.flushPending(ctx, claim.RunID); err != nil {
			return err
		}
	}
	return nil
}
