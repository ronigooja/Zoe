package control

import (
	"encoding/json"
	"strings"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
)

type monitorRequestKey struct {
	component    string
	conversation string
}

type monitorRequestBaseline struct {
	kind   string
	blocks []modelmonitor.RequestMessage
}

type monitorRequestUpdate struct {
	key      monitorRequestKey
	baseline monitorRequestBaseline
}

type monitorRequestBaselines map[monitorRequestKey]monitorRequestBaseline

func (b monitorRequestBaselines) invalidate(component string) {
	if component == "" {
		clear(b)
		return
	}
	for key := range b {
		if key.component == component {
			delete(b, key)
		}
	}
}

func (b monitorRequestBaselines) prepare(event *modelmonitor.Event) monitorRequestUpdate {
	if b == nil || (event.Type != "request" && event.Type != "error") {
		return monitorRequestUpdate{}
	}
	update := monitorRequestUpdate{key: monitorRequestKey{event.Component, event.ConversationID}}
	if event.Type != "request" || event.ConversationID == "" {
		return update
	}
	if len(event.RequestSpans) != 0 {
		text, ok := monitorOpenCodeText(event.Payload)
		if !ok {
			return update
		}
		leading := modelmonitor.LeadingOpenCodeRequestSpans(event.RequestSpans)
		blocks := make([]modelmonitor.RequestMessage, 0, len(leading))
		for _, span := range leading {
			if span.Start < 0 || span.End < span.Start || span.End > len(text) {
				break
			}
			blocks = append(blocks, modelmonitor.RequestMessage{Role: span.Role, Text: text[span.Start:span.End]})
		}
		if len(blocks) != 0 {
			update.baseline = monitorRequestBaseline{"spans", blocks}
			if skip := b.repeated(update, event.ConversationStart); skip != 0 {
				trimMonitorSpans(event, text, skip)
			}
		}
	} else if !event.Truncated && !event.Incomplete && len(event.RequestMessages) > 0 {
		body := monitorMessageBody(event)
		if body == nil {
			return update
		}
		update.baseline = monitorRequestBaseline{"messages", event.RequestMessages}
		if skip := b.repeated(update, event.ConversationStart); skip != 0 {
			event.Payload = body(skip)
		}
	}
	return update
}

func (b monitorRequestBaselines) repeated(update monitorRequestUpdate, start bool) int {
	current := update.baseline
	prior, ok := b[update.key]
	if start || !ok || current.kind != prior.kind {
		return 0
	}
	skip := 0
	for skip < min(len(prior.blocks), len(current.blocks)) && prior.blocks[skip] == current.blocks[skip] {
		skip++
	}
	if current.kind == "messages" && skip != len(prior.blocks) {
		return 0
	}
	return skip
}

func monitorOpenCodeText(payload json.RawMessage) (string, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return "", false
	}
	return monitorBodyString(fields["text"])
}

func monitorBodyString(field json.RawMessage) (string, bool) {
	var s *string
	if json.Unmarshal(field, &s) != nil || s == nil {
		return "", false
	}
	return *s, true
}

func monitorTextBody(text string) json.RawMessage {
	body, _ := json.Marshal(map[string]string{"text": text})
	return body
}

func replaceMonitorOpenCodeText(payload json.RawMessage, text string) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || fields == nil {
		return payload
	}
	fields["text"], _ = json.Marshal(text)
	body, _ := json.Marshal(fields)
	return body
}

func trimMonitorSpans(event *modelmonitor.Event, text string, skip int) {
	offset := event.RequestSpans[skip-1].End
	tail := text[offset:]
	if strings.HasPrefix(tail, "\n\n") {
		offset += 2
	} else if tail == "\n" {
		offset++
	}
	spans := append([]modelmonitor.RequestSpan(nil), event.RequestSpans[skip:]...)
	for i := range spans {
		spans[i].Start -= offset
		spans[i].End -= offset
	}
	event.Payload = replaceMonitorOpenCodeText(event.Payload, text[offset:])
	event.RequestSpans = spans
}

func monitorMessageBody(event *modelmonitor.Event) func(skip int) json.RawMessage {
	messages := event.RequestMessages
	switch event.Component {
	case "opencode_context":
		text, ok := monitorOpenCodeText(event.Payload)
		if !ok || !matchesOpenCodeText(text, messages) {
			return nil
		}
		return func(skip int) json.RawMessage {
			return replaceMonitorOpenCodeText(event.Payload, openCodeMessageText(messages[skip:]))
		}
	case "register", "compact", "steward", "ui_controller", "task_summary":
		var fields map[string]json.RawMessage
		if json.Unmarshal(event.Payload, &fields) != nil || len(fields) != 5 || len(messages) != 2 || len(fields["options"]) == 0 {
			return nil
		}
		style, _ := monitorBodyString(fields["style"])
		_, modelOK := monitorBodyString(fields["model"])
		if (style != "responses" && style != "chat") || !modelOK {
			return nil
		}
		keys := [...]string{"instructions", "input"}
		roles := [...]string{"system", "user"}
		for i, message := range messages {
			text, ok := monitorBodyString(fields[keys[i]])
			if !ok || message.Role != roles[i] || message.Text != text {
				return nil
			}
		}
		return func(skip int) json.RawMessage {
			for _, key := range keys[:skip] {
				delete(fields, key)
			}
			body, _ := json.Marshal(fields)
			return body
		}
	default:
		return nil
	}
}

func (b monitorRequestBaselines) commit(update monitorRequestUpdate) {
	key, baseline := update.key, update.baseline
	if key.component == "" {
		return
	}
	if key.conversation == "" {
		b.invalidate(key.component)
		return
	}
	if len(baseline.blocks) == 0 {
		delete(b, key)
		return
	}
	blocks := make([]modelmonitor.RequestMessage, len(baseline.blocks))
	for i, block := range baseline.blocks {
		blocks[i] = modelmonitor.RequestMessage{Role: strings.Clone(block.Role), Text: strings.Clone(block.Text)}
	}
	baseline.blocks = blocks
	b[key] = baseline
}
