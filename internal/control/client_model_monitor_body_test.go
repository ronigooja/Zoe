package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
)

func monitorMessageEvent(conversation string, blocks ...modelmonitor.RequestMessage) modelmonitor.Event {
	return modelmonitor.Event{Component: "opencode_context", ConversationID: conversation, CallID: "call", Time: time.Now().UTC(), Type: "request",
		Payload: monitorTextBody(openCodeMessageText(blocks)), RequestMessages: blocks}
}

func TestMonitorToolDefinitionsDelta(t *testing.T) {
	b := make(monitorRequestBaselines)
	const first = `[{"type":"function","function":{"name":"read"}},{"name":"code_mode"}]`
	const second = `[{"name":"code_mode","v":2},{"name":"search"}]`
	for _, tc := range []struct {
		name, tools, wantTools, wantChanges string
		reset, fresh                        bool
	}{
		{"first", first, first, "", false, false},
		{"same", first, "", "", false, false},
		{"changed", second, "", `{"added":[{"name":"search"}],"modified":[{"name":"code_mode","v":2}],"removed":[{"type":"function","name":"read"}]}`, false, false},
		{"empty", `[]`, "", `{"removed":[{"type":"","name":"code_mode"},{"type":"","name":"search"}]}`, false, false},
		{"empty again", `[]`, "", "", false, false},
		{"after gap", first, first, "", true, false},
		{"fresh", first, first, "", false, true},
		{"unobserved", "", "", "", false, false},
		{"after unobserved", first, first, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.reset {
				b.invalidate("opencode_context")
			}
			e := monitorMessageEvent("conversation")
			e.ConversationStart = tc.fresh
			fields := map[string]json.RawMessage{"text": json.RawMessage(`""`), "model": json.RawMessage(`"current"`)}
			if tc.tools != "" {
				fields["tools"] = json.RawMessage(tc.tools)
			}
			e.Payload, _ = json.Marshal(fields)
			b.commit(b.prepare(&e))
			fields = nil
			_ = json.Unmarshal(e.Payload, &fields)
			if string(fields["tools"]) != tc.wantTools || string(fields["tool_changes"]) != tc.wantChanges || string(fields["model"]) != `"current"` {
				t.Fatalf("unexpected payload: %s", e.Payload)
			}
		})
	}
}

func monitorSpanEvent(conversation string, partial bool, blocks ...modelmonitor.RequestMessage) modelmonitor.Event {
	e := monitorMessageEvent(conversation)
	var text strings.Builder
	for i, block := range blocks {
		if i > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(block.Role + ":\n")
		start := text.Len()
		text.WriteString(block.Text)
		e.RequestSpans = append(e.RequestSpans, modelmonitor.RequestSpan{Role: block.Role, Start: start, End: text.Len(), Complete: !partial || i != len(blocks)-1})
	}
	e.Payload = monitorTextBody(text.String())
	e.Truncated, e.Incomplete = partial, partial
	return e
}

func monitorClientEvent(component, conversation, style, instructions, input string) modelmonitor.Event {
	payload, _ := json.Marshal(map[string]any{"style": style, "model": "example-model", "options": map[string]any{"temperature": 0}, "instructions": instructions, "input": input})
	return modelmonitor.Event{Component: component, ConversationID: conversation, CallID: "call", Time: time.Now().UTC(), Type: "request", Payload: payload,
		RequestMessages: []modelmonitor.RequestMessage{{Role: "system", Text: instructions}, {Role: "user", Text: input}}}
}

func monitorRawEvent(t *testing.T, frame map[string]any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope["event"]
}

func assertMonitorBody(t *testing.T, raw json.RawMessage, want json.RawMessage, absent ...string) modelmonitor.Event {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"request_delta", "request_messages"} {
		if _, exists := fields[field]; exists {
			t.Fatalf("unexpected wire field %q: %s", field, raw)
		}
	}
	for _, needle := range absent {
		if bytes.Contains(raw, []byte(needle)) {
			t.Fatalf("removed text %q leaked onto the wire: %s", needle, raw)
		}
	}
	var event modelmonitor.Event
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, event.Payload) {
		t.Fatalf("body = %s, want %s", event.Payload, want)
	}
	return event
}

func TestModelMonitorRequestBodyPerSubscription(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	blocks := []modelmonitor.RequestMessage{{Role: "user", Text: "你好重复"}, {Role: "assistant", Text: "部份😀"}}
	request := monitorSpanEvent("conversation", true, blocks...)
	for range 2 {
		writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","include_opencode_context":true}`)
		if f := readClientSocket(t, c); string(f["type"]) != `"subscribed"` || f["server_request_delta"] != nil {
			t.Fatalf("ack: %s", f)
		}
		for sequence := 1; sequence <= 2; sequence++ {
			modelmonitor.Publish(request)
			f := readClientSocket(t, c)
			if string(f["type"]) != `"event"` || string(f["sequence"]) != fmt.Sprint(sequence) {
				t.Fatalf("event: %s", f)
			}
			want := request
			var absent []string
			if sequence == 2 {
				want = monitorSpanEvent("conversation", true, blocks[1:]...)
				absent = []string{blocks[0].Text}
			}
			e := assertMonitorBody(t, f["event"], want.Payload, absent...)
			if !reflect.DeepEqual(e.RequestSpans, want.RequestSpans) || !e.Truncated || !e.Incomplete {
				t.Fatalf("wrong spans or capture flags: %+v", e)
			}
		}
		writeClientSocket(t, c, `{"channel":"model_monitor","type":"unsubscribe","subscription_id":"sub"}`)
		if f := readClientSocket(t, c); string(f["type"]) != `"unsubscribed"` || f["server_request_delta"] != nil {
			t.Fatalf("unsubscribe: %s", f)
		}
	}
}

func TestModelMonitorRequestBodySourceGap(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","include_opencode_context":true}`)
	_ = readClientSocket(t, c)
	request := monitorMessageEvent("conversation", modelmonitor.RequestMessage{Role: "user", Text: "repeated-content"})
	modelmonitor.Publish(request)
	assertMonitorBody(t, readClientSocket(t, c)["event"], request.Payload)
	modelmonitor.GapFor(modelmonitor.Generation())
	modelmonitor.Publish(request)
	if f := readClientSocket(t, c); string(f["type"]) != `"gap"` {
		t.Fatalf("gap: %s", f)
	}
	assertMonitorBody(t, readClientSocket(t, c)["event"], request.Payload)
	modelmonitor.Publish(request)
	assertMonitorBody(t, readClientSocket(t, c)["event"], monitorTextBody(""), "repeated-content")
}

func TestModelMonitorScopedGapPreservesOtherBaselines(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","include_opencode_context":true}`)
	_ = readClientSocket(t, c)
	openCode := monitorMessageEvent("conversation", modelmonitor.RequestMessage{Role: "user", Text: "retained-text"})
	register := monitorClientEvent("register", "conversation", "chat", "retained-instruction", "retained-input")
	for _, request := range []modelmonitor.Event{openCode, register} {
		modelmonitor.Publish(request)
		assertMonitorBody(t, readClientSocket(t, c)["event"], request.Payload)
	}
	for _, tc := range []struct {
		component, reason string
		wantOpenCode      json.RawMessage
	}{
		{"worker_rotation", "network", monitorTextBody("")},
		{"opencode_context", "", openCode.Payload},
	} {
		modelmonitor.GapForComponent(modelmonitor.Generation(), tc.component, tc.reason)
		f := readClientSocket(t, c)
		wantReason := ""
		if tc.reason != "" {
			wantReason = fmt.Sprintf("%q", tc.reason)
		}
		if string(f["type"]) != `"gap"` || string(f["component"]) != fmt.Sprintf("%q", tc.component) || string(f["reason"]) != wantReason || f["sequence"] != nil {
			t.Fatalf("gap: %s", f)
		}
		modelmonitor.Publish(openCode)
		assertMonitorBody(t, readClientSocket(t, c)["event"], tc.wantOpenCode)
		modelmonitor.Publish(register)
		assertMonitorBody(t, readClientSocket(t, c)["event"], json.RawMessage(`{"model":"example-model","options":{"temperature":0},"style":"chat"}`))
	}
}

func TestModelMonitorSparseSpansPreserveAllTextBeyondGap(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","include_opencode_context":true}`)
	_ = readClientSocket(t, c)

	const leading = "user:\n已知"
	const unknown = "custom:\n未知😀"
	const toolHeader = "Tool result:\n"
	const toolText = `{"result":"样本"}`
	const tail = unknown + "\n\n" + toolHeader + toolText
	const text = leading + "\n\n" + tail
	top := modelmonitor.RequestSpan{Role: "user", Start: len("user:\n"), End: len(leading), Complete: true}
	tool := modelmonitor.RequestSpan{Role: "tool_result", Start: len(text) - len(toolText), End: len(text), Complete: true}
	rebased := tool
	rebased.Start -= len(leading) + 2
	rebased.End -= len(leading) + 2
	invalid := tool
	invalid.End--
	for _, tc := range []struct {
		conversation     string
		spans, wantSpans []modelmonitor.RequestSpan
		want             string
	}{
		{"sparse", []modelmonitor.RequestSpan{top, tool}, []modelmonitor.RequestSpan{top, tool}, text},
		{"sparse", []modelmonitor.RequestSpan{top, tool}, []modelmonitor.RequestSpan{rebased}, tail},
		{"sparse", []modelmonitor.RequestSpan{top, invalid}, nil, text},
		{"sparse", []modelmonitor.RequestSpan{top, tool}, []modelmonitor.RequestSpan{top, tool}, text},
		{"leading-gap", []modelmonitor.RequestSpan{tool}, []modelmonitor.RequestSpan{tool}, text},
		{"leading-gap", []modelmonitor.RequestSpan{tool}, []modelmonitor.RequestSpan{tool}, text},
	} {
		e := monitorMessageEvent(tc.conversation)
		e.Payload, e.RequestSpans = monitorTextBody(text), tc.spans
		modelmonitor.Publish(e)
		got := assertMonitorBody(t, readClientSocket(t, c)["event"], monitorTextBody(tc.want))
		if !reflect.DeepEqual(got.RequestSpans, tc.wantSpans) || got.Truncated || got.Incomplete {
			t.Fatalf("%s: spans = %+v, want %+v", tc.conversation, got.RequestSpans, tc.wantSpans)
		}
	}
}

func TestModelMonitorStructuredRequestBodyBoundaries(t *testing.T) {
	m := monitorSubscription{id: "sub", baselines: make(monitorRequestBaselines)}
	a := modelmonitor.RequestMessage{Role: "user", Text: "existing-text"}
	b := modelmonitor.RequestMessage{Role: "tool_call", Text: "tool-name\n{}"}
	changed := modelmonitor.RequestMessage{Role: "tool_result", Text: b.Text}
	short := monitorMessageEvent("conversation", a)
	long := monitorMessageEvent("conversation", a, b)
	fresh := short
	fresh.ConversationStart = true
	reply := monitorMessageEvent("conversation")
	reply.Type, reply.Truncated = "response", true
	observationError := reply
	observationError.Type = "error"
	unknown := short
	unknown.ConversationID = ""
	incomplete := short
	incomplete.Incomplete = true
	truncated := short
	truncated.Truncated = true
	unmapped := short
	unmapped.Payload = json.RawMessage(`{"text":"unmapped","other":true}`)
	otherConversation := short
	otherConversation.ConversationID = "other"
	for i, step := range []struct {
		event  modelmonitor.Event
		body   json.RawMessage
		absent []string
	}{
		{short, short.Payload, nil},
		{otherConversation, short.Payload, nil},
		{reply, reply.Payload, nil},
		{long, monitorTextBody("Tool call:\ntool-name\n{}"), []string{a.Text}},
		{long, monitorTextBody(""), []string{a.Text, "tool-name"}},
		{monitorMessageEvent("conversation", a, changed), monitorTextBody("user:\nexisting-text\n\nTool result:\ntool-name\n{}"), nil},
		{short, short.Payload, nil},
		{fresh, short.Payload, nil},
		{observationError, reply.Payload, nil},
		{short, short.Payload, nil},
		{unknown, short.Payload, nil},
		{otherConversation, short.Payload, nil},
		{short, short.Payload, nil},
		{incomplete, short.Payload, nil},
		{short, short.Payload, nil},
		{truncated, short.Payload, nil},
		{short, short.Payload, nil},
		{unmapped, unmapped.Payload, []string{a.Text}},
		{short, short.Payload, nil},
	} {
		frame, update := m.eventFrame(uint64(i+1), step.event)
		e := assertMonitorBody(t, monitorRawEvent(t, frame), step.body, step.absent...)
		if e.Truncated != step.event.Truncated || e.Incomplete != step.event.Incomplete || e.ConversationStart != step.event.ConversationStart {
			t.Fatalf("step %d changed capture flags: %+v", i+1, e)
		}
		m.baselines.commit(update)
	}
}

func TestModelMonitorModelClientRequestBody(t *testing.T) {
	m := monitorSubscription{id: "sub", baselines: make(monitorRequestBaselines)}
	sequence := uint64(0)
	for _, component := range []string{"register", "compact", "steward", "ui_controller", "task_summary"} {
		t.Run(component, func(t *testing.T) {
			responses := monitorClientEvent(component, "same-conversation", "responses", "repeat-instructions", "repeat-input")
			chat := monitorClientEvent(component, "same-conversation", "chat", "repeat-instructions", "repeat-input")
			changed := monitorClientEvent(component, "same-conversation", "chat", "repeat-instructions", "changed-input")
			for _, step := range []struct {
				event  modelmonitor.Event
				body   json.RawMessage
				absent []string
			}{
				{responses, responses.Payload, nil},
				{chat, json.RawMessage(`{"model":"example-model","options":{"temperature":0},"style":"chat"}`), []string{"repeat-instructions", "repeat-input"}},
				{changed, changed.Payload, nil},
			} {
				sequence++
				frame, update := m.eventFrame(sequence, step.event)
				assertMonitorBody(t, monitorRawEvent(t, frame), step.body, step.absent...)
				m.baselines.commit(update)
			}
		})
	}
	unknown := monitorClientEvent("worker", "unknown", "chat", "single-instructions", "single-input")
	for range 2 {
		sequence++
		frame, update := m.eventFrame(sequence, unknown)
		assertMonitorBody(t, monitorRawEvent(t, frame), unknown.Payload)
		m.baselines.commit(update)
	}
}

func TestModelMonitorSpanRequestBodyTails(t *testing.T) {
	first := modelmonitor.RequestMessage{Role: "user", Text: "重複😀"}
	second := modelmonitor.RequestMessage{Role: "assistant", Text: "new-é"}
	changed := modelmonitor.RequestMessage{Role: "assistant", Text: "changed-文"}
	for _, step := range []struct {
		name string
		base modelmonitor.Event
		body modelmonitor.Event
		tail string
		want modelmonitor.Event
	}{
		{"partial", monitorSpanEvent("conversation", true, first, second), monitorSpanEvent("conversation", true, first, second), "", monitorSpanEvent("conversation", true, second)},
		{"diverged", monitorSpanEvent("conversation", false, first, second), monitorSpanEvent("conversation", false, first, changed), "\n\nuser:\n未索引", monitorSpanEvent("conversation", false, changed)},
		{"all-indexed-hidden", monitorSpanEvent("conversation", false, first), monitorSpanEvent("conversation", false, first), "\n\nassistant:\n未索引", monitorSpanEvent("conversation", false)},
		{"cropped-separator", monitorSpanEvent("conversation", false, first), monitorSpanEvent("conversation", false, first), "\n", monitorSpanEvent("conversation", false)},
		{"no-new", monitorSpanEvent("conversation", false, first), monitorSpanEvent("conversation", false, first), "", monitorSpanEvent("conversation", false)},
	} {
		t.Run(step.name, func(t *testing.T) {
			m := monitorSubscription{id: "sub", baselines: make(monitorRequestBaselines)}
			text, _ := monitorOpenCodeText(step.body.Payload)
			step.body.Payload = monitorTextBody(text + step.tail)
			wantText, _ := monitorOpenCodeText(step.want.Payload)
			if wantText == "" {
				step.tail = strings.TrimPrefix(step.tail, "\n\n")
				if step.tail == "\n" {
					step.body.Truncated = true
					step.tail = ""
				}
			}
			want := monitorTextBody(wantText + step.tail)
			frame, initial := m.eventFrame(1, step.base)
			assertMonitorBody(t, monitorRawEvent(t, frame), step.base.Payload)
			frame, _ = m.eventFrame(2, step.body)
			assertMonitorBody(t, monitorRawEvent(t, frame), step.body.Payload)
			m.baselines.commit(initial)
			frame, _ = m.eventFrame(2, step.body)
			e := assertMonitorBody(t, monitorRawEvent(t, frame), want, first.Text)
			if !reflect.DeepEqual(e.RequestSpans, step.want.RequestSpans) || e.Truncated != step.body.Truncated || e.Incomplete != step.body.Incomplete {
				t.Fatalf("wrong spans or capture flags: %+v", e)
			}
		})
	}
}

func TestModelMonitorRequestBodyKeepsSpansAndAdvancesOnlyOnCommit(t *testing.T) {
	m := monitorSubscription{id: "sub", baselines: make(monitorRequestBaselines)}
	first := modelmonitor.RequestMessage{Role: "user", Text: strings.Repeat("repeated-é", 32)}
	second := modelmonitor.RequestMessage{Role: "assistant", Text: "accepted-😀"}
	third := modelmonitor.RequestMessage{Role: "user", Text: "still-new"}
	base := monitorSpanEvent("conversation", false, first)
	_, initial := m.eventFrame(1, base)
	m.baselines.commit(initial)

	current := monitorSpanEvent("conversation", false, first, second)
	want := monitorSpanEvent("conversation", false, second)
	frame, update := m.eventFrame(2, current)
	e := assertMonitorBody(t, monitorRawEvent(t, frame), want.Payload, "repeated-é")
	if !reflect.DeepEqual(e.RequestSpans, want.RequestSpans) {
		t.Fatalf("rebased spans differ: %+v", e.RequestSpans)
	}
	next := monitorSpanEvent("conversation", false, first, second, third)
	frame, _ = m.eventFrame(3, next)
	assertMonitorBody(t, monitorRawEvent(t, frame), monitorSpanEvent("conversation", false, second, third).Payload, "repeated-é")
	m.baselines.commit(update)
	frame, _ = m.eventFrame(3, next)
	assertMonitorBody(t, monitorRawEvent(t, frame), monitorSpanEvent("conversation", false, third).Payload, "repeated-é", second.Text)
}

func TestModelMonitorRequestBaselinesKeepAllConversationsAndBlocks(t *testing.T) {
	b := make(monitorRequestBaselines)
	block := modelmonitor.RequestMessage{Role: "user", Text: "same-block"}
	for i := 1; i <= 501; i++ {
		e := monitorMessageEvent(fmt.Sprint(i), block)
		b.commit(b.prepare(&e))
	}
	if len(b) != 501 {
		t.Fatalf("baseline count: %d", len(b))
	}
	first := monitorMessageEvent("1", block)
	b.prepare(&first)
	if !bytes.Equal(first.Payload, monitorTextBody("")) {
		t.Fatal("oldest baseline was not used")
	}
	long := make([]modelmonitor.RequestMessage, 257)
	for i := range long {
		long[i] = block
	}
	long[0].Text = strings.Repeat("界", 11*1024)
	for _, event := range []modelmonitor.Event{monitorSpanEvent("spans", false, long...), monitorMessageEvent("messages", long...)} {
		b.commit(b.prepare(&event))
		b.prepare(&event)
		if len(event.RequestSpans) != 0 || !bytes.Equal(event.Payload, monitorTextBody("")) {
			t.Fatalf("large %s baseline did not remove the entire repeated body", event.ConversationID)
		}
	}
}
