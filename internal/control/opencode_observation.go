package control

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
	"github.com/ronigooja/Zoe/internal/modelmonitor/diagnostics"
)

type openCodeObservation struct {
	Boot              string                        `json:"boot"`
	Generation        uint64                        `json:"generation"`
	RunID             string                        `json:"run_id"`
	AttemptID         string                        `json:"attempt_id"`
	Fence             uint64                        `json:"fence"`
	CallID            string                        `json:"call_id"`
	Type              string                        `json:"type"`
	Text              string                        `json:"text"`
	Truncated         bool                          `json:"truncated"`
	ConversationID    string                        `json:"conversation_id,omitempty"`
	ConversationStart bool                          `json:"conversation_start,omitempty"`
	FirstPrimarySend  bool                          `json:"first_primary_send,omitempty"`
	Incomplete        bool                          `json:"incomplete,omitempty"`
	RequestMessages   []modelmonitor.RequestMessage `json:"request_messages,omitempty"`
	RequestSpans      []modelmonitor.RequestSpan    `json:"request_spans,omitempty"`
}

var openCodeObservationID = regexp.MustCompile(`^(?:[a-f0-9]{32}|[a-f0-9]{64})$`)

func (s *Server) handleOpenCodeObservation(w http.ResponseWriter, r *http.Request) {
	var in openCodeObservation
	reject := func(reason, message string, status int) {
		if r.Method == http.MethodPost {
			diagnostics.Record("opencode_ingress", reason, "", in.Type, status)
		}
		http.Error(w, message, status)
	}
	p, ok := RunnerPrincipalFromContext(r.Context())
	if !ok || !HasRunnerScope(p, "runner:control:read") {
		reject("forbidden", "forbidden", http.StatusForbidden)
		return
	}
	session := r.PathValue("session_id")
	if session == "" {
		reject("assignment_mismatch", "assignment mismatch", http.StatusConflict)
		return
	}
	if r.Method == http.MethodPost {
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
			reject("invalid_json", "invalid request", http.StatusBadRequest)
			return
		}
		s.openCodeFreshMu.Lock()
		defer s.openCodeFreshMu.Unlock()
	}
	rows, err := s.store.DB().QueryContext(r.Context(), `SELECT r.id,r.attempt_id,r.fence,r.runner_id FROM runs r
		WHERE r.runtime_session_id=? AND r.harness='opencode' AND r.status IN ('dispatching','active','uncertain')
		AND r.desired_control='run' AND r.stopped_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM runner_observations o WHERE o.run_id=r.id AND o.fence=r.fence AND o.kind='runtime_terminated' AND json_extract(o.body,'$.runtime_session_id')=r.runtime_session_id) LIMIT 2`, session)
	if err != nil {
		reject("assignment_mismatch", "assignment mismatch", http.StatusConflict)
		return
	}
	defer rows.Close()
	var run, attempt, runner string
	var fence uint64
	if !rows.Next() || rows.Scan(&run, &attempt, &fence, &runner) != nil || rows.Next() || rows.Err() != nil || runner != p.RunnerID || attempt == "" || fence == 0 {
		reject("assignment_mismatch", "assignment mismatch", http.StatusConflict)
		return
	}
	if r.Method == http.MethodGet {
		generation := modelmonitor.OpenCodeGeneration()
		if modelObservationBoot == "" {
			generation = 0
		}
		writeJSON(w, http.StatusOK, map[string]any{"boot": modelObservationBoot, "generation": generation, "run_id": run, "attempt_id": attempt, "fence": fence, "conversation_metadata": true, "supports_request_spans": true, "supports_sparse_request_spans": true, "supports_fresh_model_conversation": true})
		return
	}
	if in.RunID != run || in.AttemptID != attempt || in.Fence != fence {
		reject("assignment_mismatch", "assignment mismatch", http.StatusConflict)
		return
	}
	if in.Boot == "" || in.Boot != modelObservationBoot || in.Generation == 0 || !openCodeObservationID.MatchString(in.CallID) || !utf8.ValidString(in.Text) || (in.Type != "request" && in.Type != "response") {
		reject("invalid_observation", "invalid request", http.StatusBadRequest)
		return
	}
	originalText := in.Text
	for _, secret := range []string{s.cfg.RunnerToken, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")} {
		if secret != "" {
			in.Text = strings.ReplaceAll(in.Text, secret, "[redacted]")
			for i := range in.RequestMessages {
				in.RequestMessages[i].Text = strings.ReplaceAll(in.RequestMessages[i].Text, secret, "[redacted]")
			}
		}
	}
	in.Text = modelObservationCredential.ReplaceAllString(in.Text, "[redacted]")
	for i := range in.RequestMessages {
		in.RequestMessages[i].Text = modelObservationCredential.ReplaceAllString(in.RequestMessages[i].Text, "[redacted]")
	}
	// Never apply offsets for the original text to changed text. The payload
	// remains usable without optional structural metadata.
	if in.Text != originalText {
		in.RequestSpans = nil
	}
	payload, _ := json.Marshal(map[string]any{"text": in.Text})
	if !matchesOpenCodeText(in.Text, in.RequestMessages) {
		in.RequestMessages = nil
	}
	if !openCodeObservationID.MatchString(in.ConversationID) {
		in.ConversationID = ""
	}
	assignment := modelmonitor.OpenCodeAssignment{RunID: run, AttemptID: attempt, Fence: fence, SessionID: session}
	modelmonitor.PublishOpenCodeFor(in.Generation, assignment, in.FirstPrimarySend, modelmonitor.Event{CallID: in.CallID, Time: time.Now().UTC(), Type: in.Type, Payload: payload, Truncated: in.Truncated,
		ConversationID: in.ConversationID, Incomplete: in.Incomplete, RequestMessages: in.RequestMessages, RequestSpans: in.RequestSpans})
	w.WriteHeader(http.StatusNoContent)
}

func matchesOpenCodeText(text string, messages []modelmonitor.RequestMessage) bool {
	return modelmonitor.RequestMessagesValid(messages) && openCodeMessageText(messages) == text
}

func openCodeMessageText(messages []modelmonitor.RequestMessage) string {
	var body strings.Builder
	for i, msg := range messages {
		label := msg.Role
		switch msg.Role {
		case "tool_call":
			label = "Tool call"
		case "tool_result":
			label = "Tool result"
		}
		if i > 0 {
			body.WriteString("\n\n")
		}
		body.WriteString(label)
		body.WriteString(":\n")
		body.WriteString(msg.Text)
	}
	return body.String()
}
