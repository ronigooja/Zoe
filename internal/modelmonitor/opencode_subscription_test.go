package modelmonitor

import (
	"testing"
	"time"
)

func TestOpenCodeContextOptInDeliversOnlyToModernSubscribers(t *testing.T) {
	legacy := Subscribe()
	defer legacy.Close()
	if OpenCodeGeneration() != 0 {
		t.Fatal("legacy subscription activated OpenCode capture")
	}
	modern := SubscribeWithOpenCodeContext()
	defer modern.Close()
	if OpenCodeGeneration() == 0 {
		t.Fatal("opt-in subscription did not activate OpenCode capture")
	}
	e := Event{Component: "opencode_context", CallID: "call", Time: time.Now(), Type: "request"}
	for range 128 {
		Publish(e)
	}
	select {
	case <-legacy.Events:
		t.Fatal("legacy received context")
	default:
	}
	timeout := time.After(time.Second)
	for range 128 {
		select {
		case item := <-modern.Events:
			if item.Event.Component != "opencode_context" {
				t.Fatal("opt-in subscriber received the wrong event")
			}
		case <-timeout:
			t.Fatal("opt-in subscriber did not receive all events")
		}
	}
	Publish(Event{Component: "worker", CallID: "call", Time: time.Now(), Type: "request"})
	select {
	case item := <-legacy.Events:
		if item.Event.Component != "worker" {
			t.Fatal("worker changed")
		}
	default:
		t.Fatal("worker missing")
	}
}
