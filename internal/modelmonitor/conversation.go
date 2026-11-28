package modelmonitor

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// RequestMessage is the redacted text of an actual request message. An event
// may include these only when they describe a complete request snapshot.
type RequestMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// RequestSpan indexes content (not its label) in OpenCode's payload.text.
// Offsets are UTF-8 byte offsets, with an exclusive end.
type RequestSpan struct {
	Role     string `json:"role"`
	Start    int    `json:"start"`
	End      int    `json:"end"`
	Complete bool   `json:"complete"`
}

func openCodeSpansValid(e *Event) bool {
	if e.Component != "opencode_context" || e.Type != "request" || len(e.RequestSpans) == 0 {
		return false
	}
	left := maxPayload - len(e.Payload) - len(`,"request_spans":`)
	if len(e.RequestSpans) > left {
		return false
	}
	var payload struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(e.Payload, &payload) != nil || !utf8.ValidString(payload.Text) {
		return false
	}
	text, offset := payload.Text, 0
	for i, span := range e.RequestSpans {
		label := span.Role
		switch span.Role {
		case "system", "developer", "user", "assistant", "tool", "function":
		case "tool_call":
			label = "Tool call"
		case "tool_result":
			label = "Tool result"
		default:
			return false
		}
		header := label + ":\n"
		if i > 0 {
			header = "\n\n" + header
		}
		if span.Start != offset+len(header) || span.End < span.Start || span.End > len(text) ||
			text[offset:span.Start] != header || !utf8.ValidString(text[span.Start:span.End]) {
			return false
		}
		if !span.Complete && (!e.Truncated || i != len(e.RequestSpans)-1 || span.End != len(text) || span.End == span.Start) {
			return false
		}
		offset = span.End
	}
	// Unindexed display text can be present even when capture itself was
	// complete (for example, when the metadata reached its budget).
	if tail := text[offset:]; tail != "" && !strings.HasPrefix(tail, "\n\n") && !(e.Truncated && tail == "\n") {
		return false
	}
	b, err := json.Marshal(e.RequestSpans)
	return err == nil && len(b) <= left
}

// RequestMessagesWithinBudget checks the combined payload and structured
// representation. Optional messages never displace the existing payload.
func RequestMessagesWithinBudget(payloadBytes, limit int, messages []RequestMessage) bool {
	left := limit - payloadBytes - len(`,"request_messages":`)
	if len(messages) == 0 || left <= 0 || len(messages) > left {
		return false
	}
	for _, m := range messages {
		switch m.Role {
		case "system", "developer", "user", "assistant", "tool", "function", "tool_call", "tool_result":
		default:
			return false
		}
		if len(m.Text) > left || !utf8.ValidString(m.Text) {
			return false
		}
		left -= len(m.Text)
	}
	b, err := json.Marshal(messages)
	return err == nil && payloadBytes+len(`,"request_messages":`)+len(b) <= limit
}

func boundConversation(e *Event) {
	if len(e.ConversationID) > 128 || !utf8.ValidString(e.ConversationID) {
		e.ConversationID = ""
	}
	if e.Type != "request" {
		e.ConversationStart = false
	}
	if e.Type != "request" || e.Truncated || e.Incomplete || !RequestMessagesWithinBudget(len(e.Payload), maxPayload, e.RequestMessages) {
		e.RequestMessages = nil
	} else {
		e.RequestMessages = append([]RequestMessage(nil), e.RequestMessages...)
	}
	if openCodeSpansValid(e) {
		e.RequestSpans = append([]RequestSpan(nil), e.RequestSpans...)
		e.RequestMessages = nil
	} else {
		e.RequestSpans = nil
	}
}
