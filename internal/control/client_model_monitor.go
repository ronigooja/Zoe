package control

import (
	"context"
	"encoding/json"
	"regexp"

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
		m := &monitorSubscription{id: f.ID, source: source, cancel: cancel, done: make(chan struct{}), baselines: make(monitorRequestBaselines)}
		ack := map[string]any{"channel": "model_monitor", "type": "subscribed", "subscription_id": f.ID}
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
	sendGap := func(component, reason string) bool {
		m.baselines.invalidate(component)
		gapFrame, _ := encodeClientFrame(struct {
			Channel        string `json:"channel"`
			Type           string `json:"type"`
			SubscriptionID string `json:"subscription_id"`
			Component      string `json:"component,omitempty"`
			Reason         string `json:"reason,omitempty"`
		}{"model_monitor", "gap", m.id, component, reason})
		if err := c.writeMonitorFrame(ctx, gapFrame); err != nil {
			if ctx.Err() == nil {
				diagnostics.Record("writer", "write_failed", m.id, "gap", 0)
				c.cancel()
			}
			return false
		}
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return
		case item, ok := <-m.source.Events:
			if !ok || ctx.Err() != nil {
				return
			}
			if item.Gap {
				if !sendGap(item.GapComponent, item.GapReason) {
					return
				}
				continue
			}
			sequence++
			frame, update := m.eventFrame(sequence, item.Event)
			data, err := encodeClientFrame(frame)
			if err != nil {
				diagnostics.Record("writer", "encode_failed", m.id, item.Event.Type, 0)
				if !sendGap("", "") {
					return
				}
				continue
			}
			if err := c.writeMonitorEvent(ctx, m.id, data); err != nil {
				if ctx.Err() == nil {
					diagnostics.Record("writer", "write_failed", m.id, item.Event.Type, 0)
					c.cancel()
				}
				return
			}
			m.baselines.commit(update)
		}
	}
}

func (m *monitorSubscription) eventFrame(sequence uint64, event modelmonitor.Event) (map[string]any, monitorRequestUpdate) {
	update := m.baselines.prepare(&event)
	return map[string]any{"channel": "model_monitor", "type": "event", "subscription_id": m.id, "sequence": sequence, "event": event}, update
}

func (c *clientSocket) writeMonitorFrame(ctx context.Context, frame []byte) error {
	if err := c.acquireWriter(ctx, true); err != nil {
		return err
	}
	defer c.releaseWriter()
	return c.writeFrame(c.ctx, frame)
}

func (c *clientSocket) writeMonitorEvent(ctx context.Context, id string, frame []byte) error {
	if int64(len(frame)) <= c.maxBytes {
		return c.writeMonitorFrame(ctx, frame)
	}
	chunk := struct {
		Channel        string `json:"channel"`
		Type           string `json:"type"`
		SubscriptionID string `json:"subscription_id"`
		Data           []byte `json:"data"`
		Final          bool   `json:"final"`
	}{"model_monitor", "event_chunk", id, []byte{}, false}
	empty, err := encodeClientFrame(chunk)
	if err != nil {
		return err
	}
	segmentBytes := (c.maxBytes - int64(len(empty))) / 4 * 3
	if segmentBytes <= 0 {
		return errClientFrameTooLarge
	}
	for len(frame) != 0 {
		n := int(min(int64(len(frame)), segmentBytes))
		chunk.Data, frame = frame[:n], frame[n:]
		chunk.Final = len(frame) == 0
		data, err := encodeClientFrame(chunk)
		if err != nil {
			return err
		}
		if err := c.writeMonitorFrame(ctx, data); err != nil {
			return err
		}
	}
	return nil
}
