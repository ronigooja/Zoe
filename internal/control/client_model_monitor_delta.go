package control

import (
	"encoding/json"
	"strings"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
)

const (
	monitorRequestGroupLimit = 500
	monitorRequestBlockLimit = 256
	monitorRequestByteLimit  = 32 * 1024
)

type monitorRequestDelta struct {
	BaseSequence uint64 `json:"base_sequence"`
	Skip         int    `json:"skip"`
	Kind         string `json:"kind"`
}

type monitorRequestDeltaEvent struct {
	modelmonitor.Event
	Delta *monitorRequestDelta `json:"request_delta"`
}

type monitorRequestKey struct {
	component    string
	conversation string
}

type monitorRequestBaseline struct {
	sequence uint64
	kind     string
	blocks   []modelmonitor.RequestMessage
}

type monitorRequestUpdate struct {
	key      monitorRequestKey
	baseline monitorRequestBaseline
}

type monitorRequestBaselines map[monitorRequestKey]monitorRequestBaseline

func (b monitorRequestBaselines) prepare(sequence uint64, event modelmonitor.Event) monitorRequestUpdate {
	if b == nil || (event.Type != "request" && event.Type != "error") {
		return monitorRequestUpdate{}
	}
	update := monitorRequestUpdate{key: monitorRequestKey{event.Component, event.ConversationID}}
	if event.Type != "request" || event.ConversationID == "" {
		return update
	}
	if len(event.RequestSpans) != 0 {
		var payload struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil {
			return update
		}
		blocks := make([]modelmonitor.RequestMessage, 0, min(len(event.RequestSpans), monitorRequestBlockLimit))
		remaining := monitorRequestByteLimit
		for _, span := range event.RequestSpans[:cap(blocks)] {
			if !span.Complete || span.Start < 0 || span.End < span.Start || span.End > len(payload.Text) {
				break
			}
			remaining -= len(span.Role) + span.End - span.Start
			if remaining < 0 {
				break
			}
			blocks = append(blocks, modelmonitor.RequestMessage{Role: span.Role, Text: payload.Text[span.Start:span.End]})
		}
		if len(blocks) != 0 {
			update.baseline = monitorRequestBaseline{sequence, "spans", blocks}
		}
	} else if !event.Truncated && !event.Incomplete && len(event.RequestMessages) > 0 && len(event.RequestMessages) <= monitorRequestBlockLimit {
		remaining := monitorRequestByteLimit
		for _, message := range event.RequestMessages {
			remaining -= len(message.Role) + len(message.Text)
			if remaining < 0 {
				return update
			}
		}
		update.baseline = monitorRequestBaseline{sequence, "messages", event.RequestMessages}
	}
	return update
}

func (b monitorRequestBaselines) delta(update monitorRequestUpdate, start bool) *monitorRequestDelta {
	current := update.baseline
	prior, ok := b[update.key]
	if start || !ok || current.kind != prior.kind {
		return nil
	}
	skip := 0
	for skip < min(len(prior.blocks), len(current.blocks)) && prior.blocks[skip] == current.blocks[skip] {
		skip++
	}
	if skip == 0 || (current.kind == "messages" && skip != len(prior.blocks)) {
		return nil
	}
	return &monitorRequestDelta{BaseSequence: prior.sequence, Skip: skip, Kind: prior.kind}
}

func (b monitorRequestBaselines) commit(update monitorRequestUpdate) {
	key, baseline := update.key, update.baseline
	if key.component == "" {
		return
	}
	if key.conversation == "" {
		for entry := range b {
			if entry.component == key.component {
				delete(b, entry)
			}
		}
		return
	}
	if baseline.sequence == 0 {
		delete(b, key)
		return
	}
	if _, ok := b[key]; !ok && len(b) >= monitorRequestGroupLimit {
		var oldest monitorRequestKey
		var sequence uint64
		for entry, stored := range b {
			if sequence == 0 || stored.sequence < sequence {
				oldest, sequence = entry, stored.sequence
			}
		}
		delete(b, oldest)
	}
	blocks := make([]modelmonitor.RequestMessage, len(baseline.blocks))
	for i, block := range baseline.blocks {
		blocks[i] = modelmonitor.RequestMessage{Role: strings.Clone(block.Role), Text: strings.Clone(block.Text)}
	}
	baseline.blocks = blocks
	b[key] = baseline
}
