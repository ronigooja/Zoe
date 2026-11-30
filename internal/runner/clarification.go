package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ronigooja/Zoe/contracts"
	"github.com/ronigooja/Zoe/internal/agents/opencode"
)

var errClarificationExpired = errors.New("runtime clarification wait expired")

func clarificationsDrained(forms []opencode.FormRequest) bool {
	if forms == nil {
		return false
	}
	for _, form := range forms {
		if form.IsTaskClarification() {
			return false
		}
	}
	return true
}

// monitorClarification distinguishes Zoe's active clarification from other
// native forms. Untrusted forms neither open a Zoe wait nor receive answers.
func (e *Engine) monitorClarification(ctx context.Context, c contracts.JobClaim, b RuntimeBinding, entry JournalEntry, pending PendingForms) (waiting, formsEmpty bool, err error) {
	if pending == nil {
		return false, false, nil
	}
	lastUnanswered := entry.WaitingRequestID
	if outstanding, err := e.Journal.PendingAnswerDelivery(ctx, c.RunID, b.SessionID); err != nil {
		return false, false, err
	} else if outstanding != nil {
		if err := e.deliverBoundAnswer(ctx, c, b, *outstanding); err != nil {
			return false, false, err
		}
		if outstanding.Question.RequestID == lastUnanswered {
			lastUnanswered = ""
		}
	}
	forms, err := pending.PendingForms(ctx, b)
	if err != nil || forms == nil {
		if entry.Phase == "waiting_question" && entry.WaitingRequestID != "" {
			if e.clarificationExpired(entry.Updated) {
				return false, false, errClarificationExpired
			}
			return true, false, nil
		}
		return false, false, nil
	}
	var question *opencode.FormRequest
	previousPresent := false
	for i := range forms {
		f := &forms[i]
		previousPresent = previousPresent || f.ID == entry.WaitingRequestID
		if f.ID == "" || !f.IsTaskClarification() {
			continue
		}
		if question == nil || f.ID == entry.WaitingRequestID {
			question = f
		}
	}
	if question == nil {
		if entry.Phase == "waiting_question" {
			if err := e.Journal.endWaitingQuestion(ctx, c, b, lastUnanswered); err != nil {
				return false, false, err
			}
		}
		return false, len(forms) == 0, nil
	}
	f := *question
	if entry.Phase != "waiting_question" || entry.WaitingRequestID != f.ID {
		var superseded string
		if !previousPresent {
			superseded = lastUnanswered
		}
		if err := e.offerClarification(ctx, c, b, f, superseded); err != nil {
			return false, false, err
		}
		return true, false, nil
	}
	if e.clarificationExpired(entry.Updated) {
		return false, false, errClarificationExpired
	}
	if ctx.Err() != nil {
		return false, false, ctx.Err()
	}
	if auth, ok := e.Control.(runtimeAuthorizationControl); ok {
		a, err := auth.RuntimeAuthorization(ctx, c.RunID, f.ID, c.Fence)
		if err == nil && a != nil {
			if a.RunID != c.RunID || a.RequestID != f.ID || a.Fence != c.Fence {
				return false, false, errors.New("runtime question authorization binding mismatch")
			}
			text := runtimeQuestionText(f)
			canonical, _ := json.Marshal(map[string]any{"run_id": c.RunID, "request_id": f.ID, "question": text})
			if a.ActionDigest != fmt.Sprintf("%x", sha256.Sum256(canonical)) {
				return false, false, errors.New("runtime question authorization digest mismatch")
			}
			if a.Decision != "answer" {
				return false, false, errors.New("invalid runtime authorization decision")
			}
			answer := contracts.RunEntry{ID: a.EntryID, Content: a.Message, Question: &contracts.RunQuestionBinding{QuestionID: a.QuestionID, RunID: c.RunID, RequestID: f.ID, ActionDigest: a.ActionDigest, Text: text}}
			if err := e.deliverBoundAnswer(ctx, c, b, answer); err != nil {
				return false, false, err
			}
			if err := e.Journal.endWaitingQuestion(ctx, c, b, ""); err != nil {
				return false, false, err
			}
		}
	}
	return true, false, nil
}

func (e *Engine) clarificationExpired(since time.Time) bool {
	return e.WaitLimit > 0 && !since.IsZero() && e.now().After(since.Add(e.WaitLimit))
}

func (e *Engine) offerClarification(ctx context.Context, c contracts.JobClaim, b RuntimeBinding, f opencode.FormRequest, superseded string) error {
	const kind = "worker_question"
	payload := map[string]any{"request_id": f.ID, "question": runtimeQuestionText(f), "title": f.Title}
	if superseded != "" {
		payload["superseded_request_id"] = superseded
	}
	raw, _ := json.Marshal(payload)
	o := contracts.RunnerObservation{ObservationID: observationID(c.RunID, c.AttemptID, c.Fence, kind, b.SessionID+"\x00"+f.ID), RunID: c.RunID, AttemptID: c.AttemptID, Fence: c.Fence, Kind: kind, OccurredAt: e.now(), RuntimeSessionID: b.SessionID, Result: raw}
	if err := e.Journal.queueWaitingQuestion(ctx, f.ID, o); err != nil {
		return err
	}
	return e.flushPending(ctx, c.RunID)
}

// queueWaitingQuestion commits the wait identity and its observation together.
// The first observation body is immutable across retries of this request.
func (j *Journal) queueWaitingQuestion(ctx context.Context, requestID string, o contracts.RunnerObservation) error {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stamp := o.OccurredAt.Format(time.RFC3339Nano)
	updated, err := tx.ExecContext(ctx, `UPDATE journal_runs SET phase='waiting_question',waiting_request_id=?,updated_at=? WHERE run_id=? AND attempt_id=? AND fence=? AND runtime_session_id=? AND phase IN ('prompt_sent','waiting_question')`, requestID, stamp, o.RunID, o.AttemptID, o.Fence, o.RuntimeSessionID)
	if err := journalOneRow(updated, err); err != nil {
		return err
	}
	body, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO journal_observations(observation_id,run_id,body,created_at) VALUES(?,?,?,?) ON CONFLICT(observation_id) DO NOTHING`, o.ObservationID, o.RunID, body, stamp); err != nil {
		return err
	}
	return tx.Commit()
}

// Retain an unanswered request while not waiting so a later successor can
// supersede it after independently verifying its absence on this session.
func (j *Journal) endWaitingQuestion(ctx context.Context, c contracts.JobClaim, b RuntimeBinding, lastUnanswered string) error {
	updated, err := j.db.ExecContext(ctx, `UPDATE journal_runs SET phase='prompt_sent',waiting_request_id=?,updated_at=? WHERE run_id=? AND attempt_id=? AND fence=? AND runtime_session_id=? AND phase='waiting_question'`, lastUnanswered, time.Now().UTC().Format(time.RFC3339Nano), c.RunID, c.AttemptID, c.Fence, b.SessionID)
	return journalOneRow(updated, err)
}
