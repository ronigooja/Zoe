package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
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
	if f := readClientSocket(t, c); string(f["type"]) != `"gap"` || string(f["subscription_id"]) != `"sub-1"` || f["component"] != nil || f["reason"] != nil {
		t.Fatalf("gap: %s", f)
	}
	modelmonitor.Publish(modelmonitor.Event{Component: "worker", CallID: "unencodable", Time: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), Type: "response"})
	if f := readClientSocket(t, c); string(f["type"]) != `"gap"` || f["component"] != nil || f["reason"] != nil {
		t.Fatalf("unencodable event did not produce a gap: %s", f)
	}
	modelmonitor.Publish(modelmonitor.Event{Component: "worker", CallID: "call", Time: time.Now().UTC(), Type: "response"})
	if f := readClientSocket(t, c); string(f["type"]) != `"event"` || string(f["sequence"]) != "3" {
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

func TestModelMonitorChunksOnlyOversizedEventsAndPreservesDeduction(t *testing.T) {
	_, base, key := clientSocketFixture(t, nil)
	c := dialClientSocket(t, base, key, "")
	c.SetReadLimit(4096)
	id := strings.Repeat("s", 128)
	writeClientSocket(t, c, fmt.Sprintf(`{"channel":"model_monitor","type":"subscribe","subscription_id":%q,"include_opencode_context":true}`, id))
	_ = readClientSocket(t, c)
	first := modelmonitor.RequestMessage{Role: "user", Text: strings.Repeat("界<&>😀", 5000)}
	second := modelmonitor.RequestMessage{Role: "assistant", Text: "partial😀"}
	request := monitorSpanEvent("conversation", true, first, second)
	request.ConversationStart = true
	request.IncompleteReasons = []string{"opaque_reasoning", "attachment_rejected"}
	modelmonitor.Publish(request)
	request.ConversationStart = false
	modelmonitor.Publish(request)
	var joined []byte
	for chunks := 1; ; chunks++ {
		f := readClientSocket(t, c)
		if string(f["channel"]) != `"model_monitor"` || string(f["type"]) != `"event_chunk"` || string(f["subscription_id"]) != fmt.Sprintf("%q", id) {
			t.Fatalf("unexpected chunk envelope: %s", f["type"])
		}
		var segment []byte
		if err := json.Unmarshal(f["data"], &segment); err != nil || len(segment) == 0 {
			t.Fatal("chunk data is not a nonempty base64 segment")
		}
		joined = append(joined, segment...)
		switch string(f["final"]) {
		case "true":
			if chunks < 2 {
				t.Fatal("oversized event used a single chunk")
			}
		case "false":
			continue
		default:
			t.Fatal("chunk final marker is not boolean")
		}
		break
	}
	request.ConversationStart = true
	wantFrame, _ := (&monitorSubscription{id: id}).eventFrame(1, request)
	want, err := encodeClientFrame(wantFrame)
	if err != nil || !bytes.Equal(joined, want) {
		t.Fatal("chunk concatenation did not reconstruct the serialized event")
	}
	f := readClientSocket(t, c)
	if string(f["type"]) != `"event"` || string(f["sequence"]) != "2" {
		t.Fatalf("small deduced event was not delivered normally: %s", f["type"])
	}
	delta := monitorSpanEvent("conversation", true, second)
	e := assertMonitorBody(t, f["event"], delta.Payload, "界")
	if len(e.RequestSpans) != 1 || e.RequestSpans[0] != delta.RequestSpans[0] || !e.Truncated || !e.Incomplete || e.ConversationStart || !slices.Equal(e.IncompleteReasons, request.IncompleteReasons) {
		t.Fatal("deduction after a chunked baseline changed metadata or flags")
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

func TestModelMonitorContentionPreservesAllEventsAndPrioritizesMCP(t *testing.T) {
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
	if err := socket.acquireWriter(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	locked := true
	defer func() {
		if locked {
			socket.releaseWriter()
		}
	}()
	for range 128 {
		modelmonitor.Publish(request)
	}
	done := make(chan error, 1)
	go func() {
		done <- socket.write(context.Background(), map[string]string{"channel": "mcp", "type": "call"})
	}()
	deadline := time.Now().Add(time.Second)
	for {
		socket.writeMu.Lock()
		waiting := socket.writeWaiters > 0
		socket.writeMu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("MCP did not wait for the active writer")
		}
		time.Sleep(time.Millisecond)
	}
	socket.releaseWriter()
	locked = false
	if f := readClientSocket(t, c); string(f["channel"]) != `"mcp"` || string(f["type"]) != `"call"` {
		t.Fatalf("MCP did not take priority: %s", f)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for seq := 2; seq <= 129; seq++ {
		f := readClientSocket(t, c)
		if string(f["type"]) != `"event"` || string(f["sequence"]) != fmt.Sprint(seq) {
			t.Fatalf("event %d missing or out of order: %s", seq, f)
		}
		assertMonitorBody(t, f["event"], json.RawMessage(`{"model":"example-model","options":{"temperature":0},"style":"chat"}`), "private-request", "private-input")
	}
	writeClientSocket(t, c, `{"channel":"unknown"}`)
	if f := readClientSocket(t, c); string(f["channel"]) != `"transport"` {
		t.Fatalf("socket unusable: %s", f)
	}
}
