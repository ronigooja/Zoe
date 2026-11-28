package control

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
	"github.com/ronigooja/Zoe/internal/modelmonitor/diagnostics"
)

var monitorID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

type monitorSubscription struct {
	id        string
	source    *modelmonitor.Subscription
	cancel    context.CancelFunc
	done      chan struct{}
	baselines monitorRequestBaselines
}

func (c *clientSocket) stopMonitor() {
	if c.monitor == nil {
		return
	}
	m := c.monitor
	c.monitor = nil
	m.source.Close()
	m.cancel()
	<-m.done
}

func (c *clientSocket) monitorWrite(value any) error {
	return c.write(c.ctx, value)
}

func (c *clientSocket) handleMonitorFrame(data []byte) {
	if c.monitor != nil {
		select {
		case <-c.monitor.done:
			c.stopMonitor()
		default:
		}
	}
	var f struct {
		Type                   string `json:"type"`
		ID                     string `json:"subscription_id"`
		IncludeOpenCodeContext bool   `json:"include_opencode_context"`
		ServerRequestDelta     bool   `json:"server_request_delta"`
	}
	if json.Unmarshal(data, &f) != nil {
		return
	}
	errorFrame := func(code string) {
		_ = c.monitorWrite(map[string]any{"channel": "model_monitor", "type": "error", "subscription_id": f.ID, "error": map[string]string{"code": code}})
	}
	if !monitorID.MatchString(f.ID) {
		f.ID = ""
		errorFrame("invalid_subscription_id")
		return
	}
	// Instance bearer authentication constructs exactly this owner principal.
	if c.owner != "owner" || c.device != "instance" {
		errorFrame("forbidden")
		return
	}
	switch f.Type {
	case "subscribe":
		if c.monitor != nil {
			errorFrame("already_subscribed")
			return
		}
		var source *modelmonitor.Subscription
		if f.IncludeOpenCodeContext {
			source = modelmonitor.SubscribeWithOpenCodeContext()
		} else {
			source = modelmonitor.Subscribe()
		}
		ctx, cancel := context.WithCancel(c.ctx)
		m := &monitorSubscription{id: f.ID, source: source, cancel: cancel, done: make(chan struct{})}
		ack := map[string]any{"channel": "model_monitor", "type": "subscribed", "subscription_id": f.ID}
		if f.ServerRequestDelta {
			m.baselines = make(monitorRequestBaselines)
			ack["server_request_delta"] = true
		}
		c.monitor = m
		if c.monitorWrite(ack) != nil {
			source.Close()
			cancel()
			close(m.done)
			c.monitor = nil
			return
		}
		go c.runMonitor(ctx, m)
	case "unsubscribe":
		if c.monitor == nil || c.monitor.id != f.ID {
			errorFrame("not_subscribed")
			return
		}
		c.stopMonitor()
		_ = c.monitorWrite(map[string]any{"channel": "model_monitor", "type": "unsubscribed", "subscription_id": f.ID})
	default:
		errorFrame("invalid_type")
	}
}

func (c *clientSocket) runMonitor(ctx context.Context, m *monitorSubscription) {
	defer diagnostics.Flush()
	defer close(m.done)
	defer m.source.Close()
	defer clear(m.baselines)
	var sequence uint64
	gapFrame := map[string]any{"channel": "model_monitor", "type": "gap", "subscription_id": m.id}
	terminal := func() {
		if ctx.Err() != nil {
			return
		}
		if c.monitorWrite(gapFrame) != nil {
			c.cancel()
			return
		}
		if ctx.Err() != nil {
			return
		}
		if c.monitorWrite(map[string]any{"channel": "model_monitor", "type": "error", "subscription_id": m.id, "error": map[string]string{"code": "subscription_ended"}}) != nil {
			c.cancel()
		}
	}
	pendingGap := false
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.source.Gap:
			terminal()
			return
		default:
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if pendingGap {
				admitted, err := c.tryMonitorWrite(gapFrame)
				if err != nil {
					c.cancel()
					return
				}
				if admitted {
					pendingGap = false
				}
			}
		case <-m.source.Gap:
			terminal()
			return
		case item := <-m.source.Events:
			if item.Gap {
				clear(m.baselines)
				pendingGap = true
			}
			if pendingGap {
				admitted, err := c.tryMonitorWrite(gapFrame)
				if err != nil {
					c.cancel()
					return
				}
				if !admitted {
					if !item.Gap {
						diagnostics.Record("writer", "admission_blocked", m.id, item.Event.Type, 0)
						sequence++
					}
					continue
				}
				pendingGap = false
			}
			if item.Gap {
				continue
			}
			sequence++
			frame, update := m.eventFrame(sequence, c.maxBytes, item.Event)
			admitted, err := c.tryMonitorWrite(frame)
			if !admitted {
				diagnostics.Record("writer", "admission_blocked", m.id, item.Event.Type, 0)
				clear(m.baselines)
				pendingGap = true
				continue
			}
			if err == errClientFrameTooLarge {
				diagnostics.Record("writer", "frame_too_large", m.id, item.Event.Type, 0)
				terminal()
				return
			}
			if err != nil {
				if ctx.Err() == nil {
					diagnostics.Record("writer", "write_failed", m.id, item.Event.Type, 0)
				}
				c.cancel()
				return
			}
			m.baselines.commit(update)
		}
	}
}

func (m *monitorSubscription) eventFrame(sequence uint64, maxBytes int64, event modelmonitor.Event) (map[string]any, monitorRequestUpdate) {
	frame := map[string]any{"channel": "model_monitor", "type": "event", "subscription_id": m.id, "sequence": sequence, "event": event}
	update := m.baselines.prepare(sequence, event)
	if event.ConversationID == "" && !event.ConversationStart && !event.Incomplete && len(event.RequestMessages) == 0 && len(event.RequestSpans) == 0 {
		return frame, update
	}
	// Marshal uses at least as many bytes as the writer (which doesn't escape
	// HTML). Prefer the original payload over additive metadata on small frames.
	tooLarge := func() bool {
		b, err := json.Marshal(frame)
		return err == nil && int64(len(b)) > maxBytes
	}
	if delta := m.baselines.delta(update, event.ConversationStart); delta != nil {
		frame["event"] = monitorRequestDeltaEvent{Event: event, Delta: delta}
		if !tooLarge() {
			return frame, update
		}
		frame["event"] = event
	}
	if tooLarge() {
		event.RequestMessages = nil
		event.RequestSpans = nil
		update.baseline = monitorRequestBaseline{}
		frame["event"] = event
		if tooLarge() {
			event.ConversationID = ""
			event.ConversationStart = false
			event.Incomplete = false
			frame["event"] = event
		}
	}
	return frame, update
}
