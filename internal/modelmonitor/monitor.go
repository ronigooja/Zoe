// Package modelmonitor provides a live-only process-local event feed.
package modelmonitor

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ronigooja/Zoe/internal/modelmonitor/diagnostics"
)

type Event struct {
	Component         string           `json:"component"`
	CallID            string           `json:"call_id"`
	Time              time.Time        `json:"time"`
	Type              string           `json:"type"`
	Payload           json.RawMessage  `json:"payload,omitempty"`
	Truncated         bool             `json:"truncated,omitempty"`
	ConversationID    string           `json:"conversation_id,omitempty"`
	ConversationStart bool             `json:"conversation_start,omitempty"`
	Incomplete        bool             `json:"incomplete,omitempty"`
	IncompleteReasons []string         `json:"incomplete_reasons,omitempty"`
	RequestMessages   []RequestMessage `json:"-"`
	RequestSpans      []RequestSpan    `json:"request_spans,omitempty"`
	ContextSources    []ContextSource  `json:"context_sources,omitempty"`
}

type Subscription struct {
	Events                 <-chan Item
	events                 chan Item
	wake                   chan struct{}
	done                   chan struct{}
	queue                  []Item
	includeOpenCodeContext bool
}

// Item is either an event or an in-band source-loss notice.
type Item struct {
	Event        Event
	Gap          bool
	GapComponent string
	GapReason    string
}

type OpenCodeAssignment struct {
	RunID, AttemptID, SessionID string
	Fence                       uint64
}

var registry = struct {
	sync.Mutex
	subs          map[*Subscription]struct{}
	generation    uint64
	openCodeFresh map[string]OpenCodeAssignment
}{subs: make(map[*Subscription]struct{})}
var count atomic.Int64

func Enabled() bool { return count.Load() != 0 }

// Generation identifies the current subscriber membership, or zero when empty.
func Generation() uint64 {
	registry.Lock()
	defer registry.Unlock()
	if len(registry.subs) == 0 {
		return 0
	}
	return registry.generation
}

// OpenCodeGeneration is zero unless a client has requested the dedicated feed.
func OpenCodeGeneration() uint64 {
	registry.Lock()
	defer registry.Unlock()
	for sub := range registry.subs {
		if sub.includeOpenCodeContext {
			return registry.generation
		}
	}
	return 0
}

func advanceGeneration() {
	registry.openCodeFresh = nil
	registry.generation++
	if registry.generation == 0 {
		registry.generation++
	}
}

func Subscribe() *Subscription {
	return subscribe(false)
}

func SubscribeWithOpenCodeContext() *Subscription {
	return subscribe(true)
}

func subscribe(include bool) *Subscription {
	events := make(chan Item, 1)
	s := &Subscription{Events: events, events: events, wake: make(chan struct{}, 1), done: make(chan struct{}), includeOpenCodeContext: include}
	registry.Lock()
	registry.subs[s] = struct{}{}
	advanceGeneration()
	count.Add(1)
	registry.Unlock()
	go s.deliver()
	return s
}

func (s *Subscription) Close() {
	registry.Lock()
	if _, ok := registry.subs[s]; ok {
		delete(registry.subs, s)
		advanceGeneration()
		count.Add(-1)
		s.queue = nil
		close(s.done)
	}
	registry.Unlock()
}

func (s *Subscription) deliver() {
	defer close(s.events)
	for {
		select {
		case <-s.done:
			return
		default:
		}
		registry.Lock()
		if len(s.queue) == 0 {
			registry.Unlock()
			select {
			case <-s.done:
				return
			case <-s.wake:
				continue
			}
		}
		item := s.queue[0]
		registry.Unlock()
		select {
		case <-s.done:
			return
		case s.events <- item:
		}
		registry.Lock()
		if len(s.queue) != 0 {
			s.queue[0] = Item{}
			s.queue = s.queue[1:]
			if len(s.queue) == 0 {
				s.queue = nil
			}
		}
		registry.Unlock()
	}
}

func Publish(e Event) {
	publish(0, false, e, OpenCodeAssignment{}, false)
}

// PublishFor delivers only if membership has not changed since Generation.
func PublishFor(generation uint64, e Event) {
	if generation == 0 {
		return
	}
	publish(generation, true, e, OpenCodeAssignment{}, false)
}

func ArmOpenCodeFresh(generation uint64, assignment OpenCodeAssignment) {
	if generation == 0 {
		return
	}
	registry.Lock()
	defer registry.Unlock()
	if generation != registry.generation {
		return
	}
	if registry.openCodeFresh == nil {
		registry.openCodeFresh = make(map[string]OpenCodeAssignment)
	}
	registry.openCodeFresh[assignment.RunID] = assignment
}

func RetireOpenCodeFresh(assignment OpenCodeAssignment) {
	registry.Lock()
	defer registry.Unlock()
	if current, ok := registry.openCodeFresh[assignment.RunID]; ok && current == assignment {
		delete(registry.openCodeFresh, assignment.RunID)
	}
}

func PublishOpenCodeFor(generation uint64, assignment OpenCodeAssignment, firstPrimarySend bool, e Event) {
	if generation == 0 {
		return
	}
	e.Component = "opencode_context"
	e.ConversationStart = false
	publish(generation, true, e, assignment, firstPrimarySend)
}

// GapFor reports source loss to the membership identified by generation.
func GapFor(generation uint64) {
	GapForComponent(generation, "", "")
}

func GapForComponent(generation uint64, component, reason string) {
	if generation == 0 {
		return
	}
	registry.Lock()
	defer registry.Unlock()
	if generation != registry.generation {
		return
	}
	enqueue(Item{Gap: true, GapComponent: component, GapReason: reason})
}

func publish(generation uint64, fenced bool, e Event, assignment OpenCodeAssignment, firstPrimarySend bool) {
	if !Enabled() {
		return
	}
	if len(e.Component) > 128 || len(e.CallID) > 128 || e.Component == "" || e.CallID == "" || e.Time.IsZero() {
		return
	}
	switch e.Type {
	case "request", "response", "error", "tool_call", "tool_result":
	default:
		return
	}
	if len(e.Payload) > 0 && !json.Valid(e.Payload) {
		e.Payload = nil
		e.Incomplete = true
	} else {
		e.Payload = append(json.RawMessage(nil), e.Payload...)
	}
	validateConversation(&e)
	sources := validatedContextSources(e)
	e.ContextSources = nil
	registry.Lock()
	defer registry.Unlock()
	if fenced && generation != registry.generation {
		diagnostics.Record("source", "stale_generation", e.CallID, e.Type, 0)
		return
	}
	if assignment.RunID != "" && e.Type == "request" && (e.ConversationID != "" || firstPrimarySend) {
		if current, ok := registry.openCodeFresh[assignment.RunID]; ok && current == assignment {
			delete(registry.openCodeFresh, assignment.RunID)
			e.ConversationStart = firstPrimarySend && e.ConversationID != ""
			if e.ConversationStart {
				e.ContextSources = sources
			}
		}
	}
	enqueue(Item{Event: e})
}

// enqueue runs under registry's lock, preserving event and gap ordering.
func enqueue(item Item) {
	component := item.Event.Component
	if item.Gap {
		component = item.GapComponent
	}
	for s := range registry.subs {
		if component == "opencode_context" && !s.includeOpenCodeContext {
			continue
		}
		if len(s.queue) == 0 {
			select {
			case s.events <- item:
				continue
			default:
			}
		}
		s.queue = append(s.queue, item)
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}
