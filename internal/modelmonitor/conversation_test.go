package modelmonitor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestStructuredRequestRetainsLargePayloadAndCopiesMessages(t *testing.T) {
	s := Subscribe()
	defer s.Close()
	for _, size := range []int{1024, 64 * 1024} {
		text := strings.Repeat("a", size)
		payload, _ := json.Marshal(text)
		messages := []RequestMessage{{Role: "user", Text: text}}
		Publish(Event{Component: "worker", CallID: "call", Type: "request", Time: time.Now(), Payload: payload, RequestMessages: messages})
		messages[0].Text = "overwritten after publish"
		e := (<-s.Events).Event
		if string(e.Payload) != string(payload) || e.Truncated || e.Incomplete {
			t.Fatal("optional metadata changed the payload")
		}
		if len(e.RequestMessages) != 1 || e.RequestMessages[0].Text != text {
			t.Fatal("structured request was not retained and copied")
		}
	}
}

func TestInvalidPayloadRemainsIncomplete(t *testing.T) {
	s := Subscribe()
	defer s.Close()
	Publish(Event{Component: "worker", CallID: "call", Type: "request", Time: time.Now(),
		Payload: json.RawMessage(`{"unfinished":`), RequestMessages: []RequestMessage{{Role: "user", Text: "not a complete observation"}}})
	e := (<-s.Events).Event
	if len(e.Payload) != 0 || len(e.RequestMessages) != 0 || !e.Incomplete || e.Truncated {
		t.Fatal("malformed payload did not retain its actual loss indicator")
	}
}

func TestOpenCodeRequestSpansValidateAndCopyWithoutChangingPayload(t *testing.T) {
	s := SubscribeWithOpenCodeContext()
	defer s.Close()
	payload := json.RawMessage(`{"text":"user:\n好\n\nTool result:\n界"}`)
	for _, tc := range []struct {
		name      string
		spans     []RequestSpan
		truncated bool
		valid     bool
	}{
		{"unindexed tail", []RequestSpan{{"user", 6, 9, true}}, false, true},
		{"partial tail", []RequestSpan{{"user", 6, 9, true}, {"tool_result", 24, 27, false}}, true, true},
		{"wrong role", []RequestSpan{{"developer", 6, 9, true}}, false, false},
		{"leading gap", []RequestSpan{{"tool_result", 24, 27, true}}, false, true},
		{"overlapping header", []RequestSpan{{"user", 6, 11, true}, {"tool_result", 24, 27, true}}, false, false},
		{"invalid late span", []RequestSpan{{"user", 6, 9, true}, {"tool_result", 24, 26, true}}, false, false},
		{"nonterminal partial", []RequestSpan{{"user", 6, 9, false}}, true, false},
		{"unmarked truncation", []RequestSpan{{"user", 6, 9, true}, {"tool_result", 24, 27, false}}, false, false},
		{"mid-code-point", []RequestSpan{{"user", 6, 8, true}}, false, false},
		{"out of bounds", []RequestSpan{{"user", 6, 100, true}}, false, false},
		{"negative", []RequestSpan{{"user", -1, -1, true}}, false, false},
	} {
		Publish(Event{Component: "opencode_context", CallID: "call", Type: "request", Time: time.Now(), Payload: payload,
			Truncated: tc.truncated, RequestSpans: tc.spans})
		firstRole := tc.spans[0].Role
		tc.spans[0].Role = "changed after publish"
		e := (<-s.Events).Event
		if string(e.Payload) != string(payload) || e.Truncated != tc.truncated || e.Incomplete {
			t.Fatalf("%s: optional spans changed payload or flags", tc.name)
		}
		if tc.valid && (len(e.RequestSpans) != len(tc.spans) || e.RequestSpans[0].Role != firstRole) || !tc.valid && len(e.RequestSpans) != 0 {
			t.Fatalf("%s: spans were not validated or copied", tc.name)
		}
	}
}
