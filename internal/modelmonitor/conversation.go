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

func openCodeSpanHeader(role string) string {
	switch role {
	case "system", "developer", "user", "assistant", "tool", "function":
		return role + ":\n"
	case "tool_call":
		return "Tool call:\n"
	case "tool_result":
		return "Tool result:\n"
	default:
		return ""
	}
}

func LeadingOpenCodeRequestSpans(spans []RequestSpan) []RequestSpan {
	offset := 0
	for i, span := range spans {
		if i != 0 {
			offset += len("\n\n")
		}
		if !span.Complete || span.Start != offset+len(openCodeSpanHeader(span.Role)) {
			return spans[:i]
		}
		offset = span.End
	}
	return spans
}

func openCodeSpansValid(e *Event) bool {
	if e.Component != "opencode_context" || e.Type != "request" || len(e.RequestSpans) == 0 {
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
		header := openCodeSpanHeader(span.Role)
		if header == "" || span.Start < len(header) || span.End < span.Start || span.End > len(text) {
			return false
		}
		headerStart := span.Start - len(header)
		if text[headerStart:span.Start] != header || !utf8.ValidString(text[span.Start:span.End]) {
			return false
		}
		if i > 0 || headerStart != 0 {
			separatorStart := headerStart - len("\n\n")
			if separatorStart < offset || text[separatorStart:headerStart] != "\n\n" {
				return false
			}
		}
		if tail := text[span.End:]; tail != "" && !strings.HasPrefix(tail, "\n\n") && !(e.Truncated && tail == "\n") {
			return false
		}
		if !span.Complete && (!e.Truncated || i != len(e.RequestSpans)-1 || span.End != len(text) || span.End == span.Start) {
			return false
		}
		offset = span.End
	}
	return true
}

func RequestMessagesValid(messages []RequestMessage) bool {
	if len(messages) == 0 {
		return false
	}
	for _, m := range messages {
		switch m.Role {
		case "system", "developer", "user", "assistant", "tool", "function", "tool_call", "tool_result":
		default:
			return false
		}
		if !utf8.ValidString(m.Text) {
			return false
		}
	}
	return true
}

func validateConversation(e *Event) {
	if len(e.ConversationID) > 128 || !utf8.ValidString(e.ConversationID) {
		e.ConversationID = ""
	}
	if e.Type != "request" {
		e.ConversationStart = false
	}
	if e.Type != "request" || e.Truncated || e.Incomplete || !RequestMessagesValid(e.RequestMessages) {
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
