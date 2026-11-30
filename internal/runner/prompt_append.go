package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ronigooja/Zoe/contracts"
)

func (c *ControlClient) RecordPromptDelivery(ctx context.Context, runID string, delivery contracts.PromptDelivery) error {
	body, err := json.Marshal(delivery)
	if err != nil {
		return err
	}
	resp, err := c.request(ctx, http.MethodPost, "/runner/v1/runs/"+url.PathEscape(runID)+"/prompt-delivery", body, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return safeHTTPError("record prompt delivery", resp.StatusCode)
	}
	return nil
}

func (e *Engine) recordPromptDelivery(ctx context.Context, c contracts.JobClaim, session, snapshot string, started bool) error {
	if control, ok := e.Control.(interface {
		RecordPromptDelivery(context.Context, string, contracts.PromptDelivery) error
	}); ok {
		return control.RecordPromptDelivery(ctx, c.RunID, contracts.PromptDelivery{AttemptID: c.AttemptID, Fence: c.Fence, SessionID: session, SnapshotID: snapshot, Started: started})
	}
	return nil
}

func (e *Engine) sendRotationPrompt(ctx context.Context, c contracts.JobClaim, b RuntimeBinding, old string, count int, prompt string) error {
	if err := e.emitSessionRotated(ctx, c, old, b.SessionID, count); err != nil {
		return err
	}
	snapshot := strconv.Itoa(count)
	if err := e.recordPromptDelivery(ctx, c, b.SessionID, snapshot, true); err != nil {
		return err
	}
	if err := e.Journal.SetPhase(ctx, c.RunID, c.AttemptID, c.Fence, "prompt_attempted"); err != nil {
		return err
	}
	observeModel(ctx, b.SessionID, "request", "rotation", prompt)
	if err := e.Runtime.Prompt(ctx, b, prompt); err != nil {
		return e.markUnknown(ctx, c)
	}
	if err := e.Journal.SetPhase(ctx, c.RunID, c.AttemptID, c.Fence, "prompt_sent"); err != nil {
		return err
	}
	return e.recordPromptDelivery(ctx, c, b.SessionID, snapshot, false)
}
