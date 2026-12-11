package control

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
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
	IncompleteReasons []string                      `json:"incomplete_reasons,omitempty"`
	RequestMessages   []modelmonitor.RequestMessage `json:"request_messages,omitempty"`
	RequestSpans      []modelmonitor.RequestSpan    `json:"request_spans,omitempty"`
	ContextSources    []modelmonitor.ContextSource  `json:"context_sources,omitempty"`
	RequestSettings   *openCodeRequestSettings      `json:"request_settings,omitempty"`
	Attachments       json.RawMessage               `json:"attachments,omitempty"`
	Usage             json.RawMessage               `json:"usage,omitempty"`
}

type openCodeRequestSettings struct {
	Model   string         `json:"model"`
	Tools   []any          `json:"tools"`
	Options map[string]any `json:"options"`
}

var openCodeObservationID = regexp.MustCompile(`^(?:[a-f0-9]{32}|[a-f0-9]{64})$`)
var openCodeCredentialKey = regexp.MustCompile(`(?i)^(?:headers|(?:x[_-])?api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|client[_-]?secret|password|secret|authorization|proxy-authorization|cookie|set-cookie)$`)
var openCodeEndpointKey = regexp.MustCompile(`(?i)^(?:url|server[_-]?url|endpoint|base[_-]?url)$`)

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
		d.UseNumber()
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
		writeJSON(w, http.StatusOK, map[string]any{"boot": modelObservationBoot, "generation": generation, "run_id": run, "attempt_id": attempt, "fence": fence, "conversation_metadata": true, "supports_request_spans": true, "supports_sparse_request_spans": true, "supports_fresh_model_conversation": true, "supports_request_settings": true, "supports_context_sources": true, "supports_attachments": true, "supports_incomplete_reasons": true})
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
	secrets := []string{s.cfg.RunnerToken, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}
	for _, secret := range secrets {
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
		in.ContextSources = nil
	}
	for i := range in.ContextSources {
		source := &in.ContextSources[i]
		if cleanOpenCodeSetting(source.Source, secrets) != source.Source {
			in.ContextSources = nil
			break
		}
		for _, item := range source.Items {
			if cleanOpenCodeSetting(item.Key, secrets) != item.Key {
				source.Items = nil
				break
			}
		}
	}
	in.IncompleteReasons = cleanOpenCodeIncompleteReasons(in.IncompleteReasons)
	body := map[string]any{"text": in.Text}
	if in.Type == "response" && len(in.Usage) > 0 && in.Usage[0] == '{' {
		body["usage"] = in.Usage
	}
	if in.Type == "request" && len(in.Attachments) != 0 {
		attachments, complete := cleanOpenCodeAttachments(in.Attachments, in.Text, in.Text != originalText, in.RequestSpans, secrets)
		in.Incomplete = in.Incomplete || !complete
		if !complete {
			in.IncompleteReasons = cleanOpenCodeIncompleteReasons(append(in.IncompleteReasons, "attachment_rejected"))
		}
		if len(attachments) != 0 {
			body["attachments"] = attachments
		}
	}
	if settings := in.RequestSettings; in.Type == "request" && settings != nil {
		if settings.Model != "" {
			body["model"] = cleanOpenCodeSetting(settings.Model, secrets)
		}
		if settings.Tools != nil {
			body["tools"] = cleanOpenCodeSetting(settings.Tools, secrets)
		}
		if settings.Options != nil {
			body["options"] = cleanOpenCodeSetting(settings.Options, secrets)
		}
	}
	payload, _ := json.Marshal(body)
	if !matchesOpenCodeText(in.Text, in.RequestMessages) || hasOpenCodeAttachmentMarker(originalText) {
		in.RequestMessages = nil
	}
	if !openCodeObservationID.MatchString(in.ConversationID) {
		in.ConversationID = ""
	}
	assignment := modelmonitor.OpenCodeAssignment{RunID: run, AttemptID: attempt, Fence: fence, SessionID: session}
	modelmonitor.PublishOpenCodeFor(in.Generation, assignment, in.FirstPrimarySend, modelmonitor.Event{CallID: in.CallID, Time: time.Now().UTC(), Type: in.Type, Payload: payload, Truncated: in.Truncated,
		ConversationID: in.ConversationID, Incomplete: in.Incomplete, IncompleteReasons: in.IncompleteReasons, RequestMessages: in.RequestMessages, RequestSpans: in.RequestSpans, ContextSources: in.ContextSources})
	w.WriteHeader(http.StatusNoContent)
}

func cleanOpenCodeIncompleteReasons(input []string) []string {
	var result []string
	seen := make(map[string]bool)
	for _, reason := range input {
		switch reason {
		case "source_unavailable", "unsupported_structure", "opaque_reasoning", "previous_context_reference", "attachment_unavailable", "attachment_omitted", "unfinished_content", "attachment_rejected":
		default:
			continue
		}
		if !seen[reason] {
			seen[reason] = true
			result = append(result, reason)
		}
		if len(result) == 8 {
			break
		}
	}
	return result
}

func cleanOpenCodeSetting(value any, secrets []string) any {
	switch value := value.(type) {
	case string:
		for _, secret := range secrets {
			if secret != "" {
				value = strings.ReplaceAll(value, secret, "[redacted]")
			}
		}
		return modelObservationCredential.ReplaceAllString(value, "[redacted]")
	case json.Number:
		for _, secret := range secrets {
			if string(value) == secret {
				return "[redacted]"
			}
		}
		return value
	case []any:
		for i, item := range value {
			value[i] = cleanOpenCodeSetting(item, secrets)
		}
		return value
	case map[string]any:
		fields := make(map[string]any, len(value))
		for key, item := range value {
			if openCodeCredentialKey.MatchString(key) {
				item = "[redacted]"
			} else if endpoint, ok := item.(string); ok && openCodeEndpointKey.MatchString(key) {
				if u, err := url.Parse(endpoint); err == nil && (u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "") {
					item = "[redacted]"
				}
			}
			fields[cleanOpenCodeSetting(key, secrets).(string)] = cleanOpenCodeSetting(item, secrets)
		}
		return fields
	default:
		return value
	}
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
