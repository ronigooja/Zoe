package modelmonitor

import (
	"encoding/json"
	"regexp"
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

// ContextSource indexes an attributed subrange of a complete outbound system
// or developer span. Item offsets are absolute in the same payload.text.
type ContextSource struct {
	Start  int                 `json:"start"`
	End    int                 `json:"end"`
	Source string              `json:"source"`
	Items  []ContextSourceItem `json:"items,omitempty"`
}

type ContextSourceItem struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Key   string `json:"key"`
}

var contextPromptSource = regexp.MustCompile(`^prompts/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var contextSourceKey = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._/-]*$`)

func validatedContextSources(e Event) []ContextSource {
	if e.Component != "opencode_context" || e.Type != "request" || len(e.RequestSpans) == 0 || len(e.ContextSources) == 0 {
		return nil
	}
	var payload struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(e.Payload, &payload) != nil {
		return nil
	}
	var sources []ContextSource
	previousEnd, spanIndex := 0, 0
	for _, source := range e.ContextSources {
		switch source.Source {
		case "agent system", "built-in default", "model identity", "plugin", "instructions":
		default:
			if !contextPromptSource.MatchString(source.Source) {
				return nil
			}
		}
		if source.Start < previousEnd || source.End <= source.Start || source.End > len(payload.Text) ||
			!utf8.ValidString(payload.Text[source.Start:source.End]) {
			return nil
		}
		for spanIndex < len(e.RequestSpans) && e.RequestSpans[spanIndex].End <= source.Start {
			spanIndex++
		}
		if spanIndex == len(e.RequestSpans) {
			return nil
		}
		span := e.RequestSpans[spanIndex]
		if !span.Complete || (span.Role != "system" && span.Role != "developer") || source.Start < span.Start || source.End > span.End {
			return nil
		}
		if source.Source != "instructions" || !contextItemsValid(payload.Text, source) {
			source.Items = nil
		} else {
			source.Items = append([]ContextSourceItem(nil), source.Items...)
		}
		sources = append(sources, source)
		previousEnd = source.End
	}
	return sources
}

func contextItemsValid(text string, source ContextSource) bool {
	end := source.Start
	keys := make(map[string]struct{}, len(source.Items))
	for i, item := range source.Items {
		if item.Start < end || item.End <= item.Start || item.End > source.End || !utf8.ValidString(text[item.Start:item.End]) || !contextSourceKey.MatchString(item.Key) {
			return false
		}
		if (i == 0 && item.Start != end) || (i != 0 && text[end:item.Start] != "\n\n") {
			return false
		}
		if _, exists := keys[item.Key]; exists {
			return false
		}
		keys[item.Key] = struct{}{}
		end = item.End
	}
	return end == source.End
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
