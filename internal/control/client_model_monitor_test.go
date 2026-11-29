package control

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/internal/logging"
	"github.com/ronigooja/Zoe/internal/modelmonitor"
	"github.com/ronigooja/Zoe/internal/modelmonitor/diagnostics"
)

func TestModelMonitorSubscription(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub-1"}`)
	if f := readClientSocket(t, c); string(f["type"]) != `"subscribed"` || f["server_request_delta"] != nil {
		t.Fatalf("ack: %s", f)
	}
	modelmonitor.Publish(modelmonitor.Event{Component: "worker", CallID: "call", Time: time.Now().UTC(), Type: "request", Payload: json.RawMessage(`{"a":1}`)})
	f := readClientSocket(t, c)
	if string(f["type"]) != `"event"` || string(f["sequence"]) != "1" {
		t.Fatalf("event: %s", f)
	}
	modelmonitor.GapFor(modelmonitor.Generation())
	if f := readClientSocket(t, c); string(f["type"]) != `"gap"` || string(f["subscription_id"]) != `"sub-1"` {
		t.Fatalf("gap: %s", f)
	}
	modelmonitor.Publish(modelmonitor.Event{Component: "worker", CallID: "call", Time: time.Now().UTC(), Type: "response"})
	if f := readClientSocket(t, c); string(f["type"]) != `"event"` || string(f["sequence"]) != "2" {
		t.Fatalf("event after gap: %s", f)
	}
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"unsubscribe","subscription_id":"sub-1"}`)
	if f := readClientSocket(t, c); string(f["type"]) != `"unsubscribed"` {
		t.Fatalf("unsubscribe: %s", f)
	}
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"bad id"}`)
	if f := readClientSocket(t, c); string(f["type"]) != `"error"` {
		t.Fatalf("invalid id: %s", f)
	}
}

func TestModelMonitorOversizeEndsSubscription(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub"}`)
	_ = readClientSocket(t, c)
	modelmonitor.Publish(modelmonitor.Event{Component: "worker", CallID: "call", Time: time.Now().UTC(), Type: "request", Payload: json.RawMessage(`"` + strings.Repeat("x", 5000) + `"`)})
	if f := readClientSocket(t, c); string(f["type"]) != `"gap"` {
		t.Fatalf("gap: %s", f)
	}
	if f := readClientSocket(t, c); string(f["type"]) != `"error"` || string(f["error"]) != `{"code":"subscription_ended"}` {
		t.Fatalf("terminal: %s", f)
	}
}

func TestModelMonitorIngressMessagesAreNotOnTheWire(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub"}`)
	_ = readClientSocket(t, c)
	text := strings.Repeat("x", 3000)
	payload, _ := json.Marshal(text)
	modelmonitor.Publish(modelmonitor.Event{Component: "worker", CallID: "call", Time: time.Now().UTC(), Type: "request", Payload: payload,
		ConversationID: "conversation", ConversationStart: true, RequestMessages: []modelmonitor.RequestMessage{{Role: "user", Text: text}}})
	f := readClientSocket(t, c)
	event := assertMonitorBody(t, f["event"], payload)
	if event.ConversationID != "conversation" || !event.ConversationStart || event.Truncated {
		t.Fatalf("unexpected small-frame result: type=%s", f["type"])
	}
}

func TestModelMonitorDropsSpansBeforePayloadOrCaptureFlagsToFitFrame(t *testing.T) {
	m := monitorSubscription{id: "sub"}
	payload := json.RawMessage(`{"text":"user:\nhello\n\nassistant:\nh"}`)
	event := modelmonitor.Event{Component: "opencode_context", CallID: "call", Type: "request", Time: time.Now().UTC(),
		Payload: payload, ConversationID: "conversation", Truncated: true, Incomplete: true}
	baseFrame, _ := m.eventFrame(1, 4096, event)
	base, _ := json.Marshal(baseFrame)
	event.RequestSpans = []modelmonitor.RequestSpan{
		{Role: "user", Start: 6, End: 11, Complete: true},
		{Role: "assistant", Start: 24, End: 25},
	}
	fullFrame, _ := m.eventFrame(1, 4096, event)
	full := fullFrame["event"].(modelmonitor.Event)
	if len(full.RequestSpans) != 2 {
		t.Fatal("available frame space lost request spans")
	}
	trimmedFrame, _ := m.eventFrame(1, int64(len(base)), event)
	trimmed, _ := json.Marshal(trimmedFrame)
	if !bytes.Equal(base, trimmed) {
		t.Fatal("optional spans displaced the original payload or flags")
	}
	minimalEvent := event
	minimalEvent.ConversationID = ""
	minimalEvent.RequestSpans = nil
	minimalFrame, _ := m.eventFrame(1, 4096, minimalEvent)
	minimal, _ := json.Marshal(minimalFrame)
	trimmedFrame, _ = m.eventFrame(1, int64(len(minimal)), event)
	trimmed, _ = json.Marshal(trimmedFrame)
	if !bytes.Equal(minimal, trimmed) {
		t.Fatal("optional conversation metadata displaced the original payload or flags")
	}
}

func TestModelMonitorContentionShedsWithoutClosingSocket(t *testing.T) {
	diagnostics.Flush()
	var output bytes.Buffer
	old, level := log.Writer(), logging.CurrentLevel()
	log.SetOutput(&output)
	logging.SetLevel(logging.Info)
	t.Cleanup(func() {
		diagnostics.Flush()
		log.SetOutput(old)
		logging.SetLevel(level)
	})
	s, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub"}`)
	_ = readClientSocket(t, c)
	request := monitorClientEvent("register", "conversation", "chat", "private-request", "private-input")
	modelmonitor.Publish(request)
	assertMonitorBody(t, readClientSocket(t, c)["event"], request.Payload)
	s.clientSockets.mu.Lock()
	socket := s.clientSockets.devices["instance"]
	s.clientSockets.mu.Unlock()
	socket.writeMu.Lock()
	modelmonitor.Publish(request)
	// Wait for the monitor to consume the queued event while the writer is busy.
	time.Sleep(100 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		done <- socket.write(context.Background(), map[string]string{"channel": "mcp", "type": "call"})
	}()
	socket.writeMu.Unlock()
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		f := readClientSocket(t, c)
		seen[string(f["channel"])+":"+string(f["type"])] = true
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !seen[`"model_monitor":"gap"`] || !seen[`"mcp":"call"`] {
		t.Fatalf("frames: %v", seen)
	}
	diagnostics.Flush()
	if !strings.Contains(output.String(), "stage=writer reason=admission_blocked") || strings.Contains(output.String(), "private-request") {
		t.Fatal("missing or unsafe monitor writer diagnostic")
	}
	modelmonitor.Publish(request)
	if f := readClientSocket(t, c); string(f["type"]) != `"event"` || string(f["sequence"]) != "3" {
		t.Fatalf("subscription did not survive: %s", f)
	} else {
		assertMonitorBody(t, f["event"], request.Payload)
	}
	modelmonitor.Publish(request)
	assertMonitorBody(t, readClientSocket(t, c)["event"], json.RawMessage(`{"model":"example-model","options":{"temperature":0},"style":"chat"}`), "private-request", "private-input")
	writeClientSocket(t, c, `{"channel":"unknown"}`)
	if f := readClientSocket(t, c); string(f["channel"]) != `"transport"` {
		t.Fatalf("socket unusable: %s", f)
	}
}
