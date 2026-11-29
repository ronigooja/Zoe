package modelmonitor

import (
	"strconv"
	"testing"
	"time"
)

func TestSlowSubscriberKeepsQueuedEventsAndGapsInOrder(t *testing.T) {
	s := Subscribe()
	defer s.Close()
	g := Generation()
	for i := range 512 {
		PublishFor(g, Event{Component: "worker", CallID: strconv.Itoa(i), Time: time.Now(), Type: "request"})
		if i%2 == 0 {
			GapFor(g)
		}
	}
	if !Enabled() || Generation() != g {
		t.Fatal("slow subscriber changed capture generation")
	}
	timeout := time.After(time.Second)
	next := func() Item {
		t.Helper()
		select {
		case item, ok := <-s.Events:
			if !ok {
				t.Fatal("slow subscriber was closed")
			}
			return item
		case <-timeout:
			t.Fatal("slow subscriber did not receive the complete backlog")
			return Item{}
		}
	}
	for i := range 512 {
		if item := next(); item.Gap || item.Event.CallID != strconv.Itoa(i) {
			t.Fatalf("event %d missing or out of order: %+v", i, item)
		}
		if i%2 == 0 && !next().Gap {
			t.Fatalf("gap after event %d not delivered", i)
		}
	}
}

func TestGenerationFencesMembershipChanges(t *testing.T) {
	if Generation() != 0 {
		t.Fatal("expected disabled generation")
	}
	a := Subscribe()
	defer a.Close()
	g := Generation()
	b := Subscribe()
	defer b.Close()
	if Generation() <= g {
		t.Fatal("subscription did not advance generation")
	}
	e := Event{Component: "worker", CallID: "call", Time: time.Now(), Type: "request"}
	PublishFor(g, e)
	select {
	case <-a.Events:
		t.Fatal("stale event delivered")
	default:
	}
	select {
	case <-b.Events:
		t.Fatal("stale event delivered to new subscriber")
	default:
	}
	g = Generation()
	b.Close()
	if Generation() <= g {
		t.Fatal("removal did not advance generation")
	}
	PublishFor(g, e)
	select {
	case <-a.Events:
		t.Fatal("event survived membership removal")
	default:
	}
	PublishFor(Generation(), e)
	select {
	case <-a.Events:
	default:
		t.Fatal("current event not delivered")
	}
	a.Close()
	if Generation() != 0 {
		t.Fatal("generation should be zero without subscribers")
	}
}

func TestGapForOrderedFencedAndRetained(t *testing.T) {
	a := Subscribe()
	defer a.Close()
	g := Generation()
	e := Event{Component: "worker", CallID: "call", Time: time.Now(), Type: "request"}
	PublishFor(g, e)
	GapFor(g)
	PublishFor(g, e)
	first, second, third := <-a.Events, <-a.Events, <-a.Events
	if first.Gap || !second.Gap || third.Gap {
		t.Fatal("gap not ordered between events")
	}
	if Generation() != g {
		t.Fatal("gap retired subscription")
	}
	b := Subscribe()
	defer b.Close()
	GapFor(g)
	GapFor(0)
	select {
	case <-a.Events:
		t.Fatal("stale gap delivered")
	default:
	}
	select {
	case <-b.Events:
		t.Fatal("stale gap delivered to new subscriber")
	default:
	}
	GapFor(Generation())
	if !(<-a.Events).Gap || !(<-b.Events).Gap {
		t.Fatal("current gap missing")
	}
}

func TestCloseStopsDeliveryWithBacklog(t *testing.T) {
	s := Subscribe()
	defer s.Close()
	g := Generation()
	for range 512 {
		GapFor(g)
	}
	s.Close()
	if Generation() != 0 {
		t.Fatal("closed subscription remains registered")
	}
	timeout := time.After(time.Second)
	for delivered := 0; ; delivered++ {
		select {
		case _, ok := <-s.Events:
			if !ok {
				return
			}
			if delivered >= 2 {
				t.Fatal("closed subscription continued delivering its backlog")
			}
		case <-timeout:
			t.Fatal("closed subscription left the delivery loop running")
		}
	}
}
