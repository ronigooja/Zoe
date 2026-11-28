package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
)

func monitorDeltaMessageEvent(component, conversation string, text ...string) modelmonitor.Event {
	e := modelmonitor.Event{Component: component, ConversationID: conversation, CallID: "call", Time: time.Now().UTC(), Type: "request", Payload: json.RawMessage(`{"original":true}`)}
	for _, block := range text {
		e.RequestMessages = append(e.RequestMessages, modelmonitor.RequestMessage{Role: "user", Text: block})
	}
	return e
}

func monitorDeltaSpanEvent(conversation string, partial bool, blocks ...modelmonitor.RequestMessage) modelmonitor.Event {
	e := monitorDeltaMessageEvent("opencode_context", conversation)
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
	e.Payload, _ = json.Marshal(map[string]string{"text": text.String()})
	e.Truncated, e.Incomplete = partial, partial
	return e
}

func assertMonitorDelta(t *testing.T, raw json.RawMessage, want *monitorRequestDelta) modelmonitor.Event {
	t.Helper()
	var decoded monitorRequestDeltaEvent
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Delta; (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Fatalf("delta = %+v, want %+v (event %s)", got, want, raw)
	}
	return decoded.Event
}

func TestModelMonitorNegotiatesRequestDeltaPerSubscription(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	for _, optIn := range []bool{true, false, true} {
		writeClientSocket(t, c, fmt.Sprintf(`{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","include_opencode_context":true,"server_request_delta":%t}`, optIn))
		if f := readClientSocket(t, c); string(f["type"]) != `"subscribed"` || (optIn && string(f["server_request_delta"]) != "true") || (!optIn && f["server_request_delta"] != nil) {
			t.Fatalf("ack: %s", f)
		}
		blocks := []modelmonitor.RequestMessage{{Role: "user", Text: "你好"}, {Role: "assistant", Text: "partial"}}
		request := monitorDeltaSpanEvent("conversation", true, blocks...)
		for sequence := 1; sequence <= 2; sequence++ {
			modelmonitor.Publish(request)
			f := readClientSocket(t, c)
			if string(f["type"]) != `"event"` || string(f["sequence"]) != fmt.Sprint(sequence) {
				t.Fatalf("event: %s", f)
			}
			var want *monitorRequestDelta
			if sequence == 2 && optIn {
				want = &monitorRequestDelta{1, 1, "spans"}
			}
			e := assertMonitorDelta(t, f["event"], want)
			if !bytes.Equal(e.Payload, request.Payload) || len(e.RequestSpans) != 2 || e.RequestSpans[1] != request.RequestSpans[1] || !e.Truncated || !e.Incomplete {
				t.Fatalf("modified request observation: %+v", e)
			}
		}
		writeClientSocket(t, c, `{"channel":"model_monitor","type":"unsubscribe","subscription_id":"sub"}`)
		if f := readClientSocket(t, c); string(f["type"]) != `"unsubscribed"` || f["server_request_delta"] != nil {
			t.Fatalf("unsubscribe: %s", f)
		}
	}
}

func TestModelMonitorRequestDeltaSourceGap(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","server_request_delta":true}`)
	_ = readClientSocket(t, c)
	request := monitorDeltaMessageEvent("worker", "conversation", "text")
	modelmonitor.Publish(request)
	assertMonitorDelta(t, readClientSocket(t, c)["event"], nil)
	modelmonitor.GapFor(modelmonitor.Generation())
	modelmonitor.Publish(request)
	if f := readClientSocket(t, c); string(f["type"]) != `"gap"` {
		t.Fatalf("gap: %s", f)
	}
	assertMonitorDelta(t, readClientSocket(t, c)["event"], nil)
	modelmonitor.Publish(request)
	assertMonitorDelta(t, readClientSocket(t, c)["event"], &monitorRequestDelta{2, 1, "messages"})
}

func TestModelMonitorRequestDeltaMessageBoundaries(t *testing.T) {
	m := monitorSubscription{id: "sub", baselines: make(monitorRequestBaselines)}
	request := func(text ...string) modelmonitor.Event {
		return monitorDeltaMessageEvent("register", "conversation", text...)
	}
	fresh := request("a")
	fresh.ConversationStart = true
	shortReply := request()
	shortReply.Type, shortReply.Truncated = "response", true
	observationError := request()
	observationError.Type = "error"
	unknown := request("a")
	unknown.ConversationID = ""
	incomplete := request("a")
	incomplete.Incomplete = true
	truncated := request("a")
	truncated.Truncated = true
	roleChange := request("a")
	roleChange.RequestMessages[0].Role = "assistant"
	for i, step := range []struct {
		event modelmonitor.Event
		base  uint64
		skip  int
	}{
		{request("a", "b"), 0, 0},
		{request("a", "different"), 0, 0},
		{request("a"), 0, 0},
		{shortReply, 0, 0},
		{request("a", "b"), 3, 1},
		{fresh, 0, 0},
		{request("a"), 6, 1},
		{observationError, 0, 0},
		{request("a"), 0, 0},
		{unknown, 0, 0},
		{request("a"), 0, 0},
		{request(), 0, 0},
		{request("a"), 0, 0},
		{incomplete, 0, 0},
		{request("a"), 0, 0},
		{truncated, 0, 0},
		{request("a"), 0, 0},
		{roleChange, 0, 0},
		{request("é"), 0, 0},
		{request("e\u0301"), 0, 0},
		{monitorDeltaMessageEvent("recall", "conversation", "e\u0301"), 0, 0},
		{request("e\u0301", "new"), 20, 1},
	} {
		frame, update := m.eventFrame(uint64(i+1), 4096, step.event)
		raw, _ := json.Marshal(frame["event"])
		var want *monitorRequestDelta
		if step.skip != 0 {
			want = &monitorRequestDelta{step.base, step.skip, "messages"}
		}
		assertMonitorDelta(t, raw, want)
		m.baselines.commit(update)
	}
}

func TestModelMonitorRequestDeltaSpanPrefixAndFrameBudget(t *testing.T) {
	m := monitorSubscription{id: "sub", baselines: make(monitorRequestBaselines)}
	first := modelmonitor.RequestMessage{Role: "user", Text: "你好"}
	second := modelmonitor.RequestMessage{Role: "assistant", Text: "second"}
	changed := modelmonitor.RequestMessage{Role: "assistant", Text: "different"}
	request := monitorDeltaSpanEvent("conversation", true, first, second)
	complete := monitorDeltaSpanEvent("conversation", false, first, second, changed)
	diverged := monitorDeltaSpanEvent("conversation", false, first, changed)
	_, initial := m.eventFrame(1, 4096, request)
	frame, _ := m.eventFrame(2, 4096, complete)
	raw, _ := json.Marshal(frame["event"])
	assertMonitorDelta(t, raw, nil)
	m.baselines.commit(initial)
	frame, update := m.eventFrame(2, 4096, complete)
	raw, _ = json.Marshal(frame["event"])
	assertMonitorDelta(t, raw, &monitorRequestDelta{1, 1, "spans"})
	m.baselines.commit(update)
	fullUndelta, _ := (&monitorSubscription{id: m.id}).eventFrame(3, 4096, diverged)
	fullBytes, _ := json.Marshal(fullUndelta)
	base := diverged
	base.RequestSpans = nil
	baseFrame, _ := m.eventFrame(4, 4096, base)
	baseBytes, _ := json.Marshal(baseFrame)
	frame, _ = m.eventFrame(3, 4096, diverged)
	raw, _ = json.Marshal(frame["event"])
	assertMonitorDelta(t, raw, &monitorRequestDelta{2, 1, "spans"})
	frame, update = m.eventFrame(3, int64(len(fullBytes)), diverged)
	trimmed, _ := json.Marshal(frame)
	if !bytes.Equal(trimmed, fullBytes) {
		t.Fatal("delta displaced span metadata")
	}
	m.baselines.commit(update)
	frame, update = m.eventFrame(4, int64(len(baseBytes)), diverged)
	trimmed, _ = json.Marshal(frame)
	if !bytes.Equal(trimmed, baseBytes) {
		t.Fatal("span metadata displaced the original payload")
	}
	m.baselines.commit(update)
	frame, _ = m.eventFrame(5, 4096, diverged)
	raw, _ = json.Marshal(frame["event"])
	assertMonitorDelta(t, raw, nil)
}

func TestModelMonitorRequestBaselineLimits(t *testing.T) {
	b := make(monitorRequestBaselines)
	for i := 1; i <= monitorRequestGroupLimit+1; i++ {
		b.commit(b.prepare(uint64(i), monitorDeltaMessageEvent("worker", fmt.Sprint(i), "base")))
	}
	if len(b) != monitorRequestGroupLimit || b.delta(b.prepare(1000, monitorDeltaMessageEvent("worker", "1", "base")), false) != nil {
		t.Fatal("oldest baseline was not evicted")
	}
	long := make([]modelmonitor.RequestMessage, monitorRequestBlockLimit+1)
	for i := range long {
		long[i] = modelmonitor.RequestMessage{Role: "user", Text: "base"}
	}
	span := monitorDeltaSpanEvent("span", false, long...)
	b.commit(b.prepare(1000, span))
	if got := b.delta(b.prepare(1001, span), false); got == nil || got.Skip != monitorRequestBlockLimit {
		t.Fatalf("span prefix exceeded bound: %+v", got)
	}
	message := monitorDeltaMessageEvent("worker", "oversize")
	message.RequestMessages = long
	for _, event := range []modelmonitor.Event{message, monitorDeltaMessageEvent("worker", "bytes", strings.Repeat("x", monitorRequestByteLimit+1))} {
		update := b.prepare(1002, event)
		b.commit(update)
		if _, ok := b[update.key]; ok {
			t.Fatal("unbounded full snapshot retained")
		}
	}
}
