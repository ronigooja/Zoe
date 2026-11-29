package modelmonitor

import (
	"encoding/json"
	"testing"
)

func TestValidatedContextSources(t *testing.T) {
	text := "developer:\n甲\n\n乙\n\nuser:\nquestion"
	payload, _ := json.Marshal(map[string]string{"text": text})
	e := Event{Component: "opencode_context", Type: "request", Payload: payload, RequestSpans: []RequestSpan{
		{Role: "developer", Start: 11, End: 19, Complete: true},
		{Role: "user", Start: 27, End: len(text), Complete: true},
	}}
	for _, tc := range []struct {
		name    string
		sources []ContextSource
		want    int
		items   int
	}{
		{"multiple source ranges", []ContextSource{{Start: 11, End: 14, Source: "agent system"}, {Start: 16, End: 19, Source: "instructions"}}, 2, 0},
		{"unknown source", []ContextSource{{Start: 11, End: 19, Source: "random file"}}, 0, 0},
		{"inside UTF-8 scalar", []ContextSource{{Start: 12, End: 19, Source: "instructions"}}, 0, 0},
		{"inside unprivileged role", []ContextSource{{Start: 27, End: len(text), Source: "instructions"}}, 0, 0},
		{"overlap", []ContextSource{{Start: 11, End: 19, Source: "agent system"}, {Start: 16, End: 19, Source: "instructions"}}, 0, 0},
		{"valid items", []ContextSource{{Start: 11, End: 19, Source: "instructions", Items: []ContextSourceItem{
			{Start: 11, End: 14, Key: "core/codemode"}, {Start: 16, End: 19, Key: "core/environment"},
		}}}, 1, 2},
		{"sparse items dropped", []ContextSource{{Start: 11, End: 19, Source: "instructions", Items: []ContextSourceItem{
			{Start: 16, End: 19, Key: "core/environment"},
		}}}, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.ContextSources = tc.sources
			got := validatedContextSources(e)
			if len(got) != tc.want || (len(got) > 0 && len(got[len(got)-1].Items) != tc.items) {
				t.Fatalf("got %#v, want %d sources and %d items", got, tc.want, tc.items)
			}
		})
	}
}
