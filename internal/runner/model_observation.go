package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ronigooja/Zoe/contracts"
	"github.com/ronigooja/Zoe/internal/agents/opencode"
	"github.com/ronigooja/Zoe/internal/modelmonitor/diagnostics"
)

type observationKey struct{}
type rotationObservationKey struct{}
type observationLease struct {
	Boot                 string `json:"boot"`
	Generation           uint64 `json:"generation"`
	ConversationMetadata bool   `json:"conversation_metadata"`
	SupportsScopedGaps   bool   `json:"supports_scoped_gaps"`
	expires              time.Time
}
type observationItem struct {
	lease                   observationLease
	source, typ, call, text string
	truncated               bool
	conversationStart       bool
}
type observationAdmission struct {
	ctx    context.Context
	result chan *observationLease
}
type observationSender struct {
	runID     string
	admit     chan observationAdmission
	mu        sync.Mutex
	lease     *observationLease
	queue     []observationItem
	wake      chan struct{}
	closed    bool
	secrets   []string
	seen      map[string]bool
	gaps      map[observationGap]*observationLease
	baselines map[string]pollBaseline
}

type observationGap struct {
	source string
	reason string
}

const (
	pollBaselineUnknown   = "poll_baseline_unknown"
	observationUploadLoss = "upload_loss"
)

type pollBaseline struct {
	boot       string
	generation uint64
	since      time.Time
	blocked    map[string]bool
	fresh      bool
}

func sameLease(a, b *observationLease) bool {
	return a != nil && b != nil && a.Boot == b.Boot && a.Generation == b.Generation
}

func validObservationLease(lease *observationLease) bool {
	return lease != nil && (lease.expires.IsZero() || time.Now().Before(lease.expires))
}

var credentialPattern = regexp.MustCompile(`(?i)(bearer\s+|(?:api[_-]?key|access[_-]?token|refresh[_-]?token|password|secret|authorization)\s*[:=]\s*["']?)[^\s"',;]+|\b(?:sk|ghp|github_pat)_[A-Za-z0-9_-]{8,}\b|\bsk-[A-Za-z0-9_-]{8,}\b`)

func redactObservation(s string, secrets []string) (string, bool) {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	s = credentialPattern.ReplaceAllString(s, "[redacted]")
	return s, false
}

func startModelObservation(ctx context.Context, e *Engine, c contracts.JobClaim, fresh bool) context.Context {
	client, ok := e.Control.(*ControlClient)
	if !ok {
		return ctx
	}
	s := &observationSender{runID: c.RunID, admit: make(chan observationAdmission, 1), wake: make(chan struct{}, 1), secrets: []string{client.token}, seen: make(map[string]bool)}
	if runtime, ok := e.Runtime.(OpenCodeRuntime); ok {
		s.secrets = append(s.secrets, runtime.Password)
	}
	if runtime, ok := e.Runtime.(*OpenCodeRuntime); ok {
		s.secrets = append(s.secrets, runtime.Password)
	}
	go s.run(ctx, client, c, fresh)
	return context.WithValue(ctx, observationKey{}, s)
}

func syncInitialObservation(ctx context.Context) *observationLease {
	s, _ := ctx.Value(observationKey{}).(*observationSender)
	if s == nil || s.admit == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	result := make(chan *observationLease, 1)
	select {
	case s.admit <- observationAdmission{ctx: ctx, result: result}:
	case <-ctx.Done():
		return nil
	}
	select {
	case lease := <-result:
		return lease
	case <-ctx.Done():
		return nil
	}
}

func (s *observationSender) run(ctx context.Context, c *ControlClient, claim contracts.JobClaim, fresh bool) {
	defer diagnostics.Flush()
	path := "/runner/v1/runs/" + url.PathEscape(claim.RunID) + "/model-observation"
	refresh := func(parent context.Context) *observationLease {
		requestCtx, cancel := context.WithTimeout(parent, time.Second)
		defer cancel()
		r, err := c.request(requestCtx, http.MethodGet, path+"?attempt_id="+url.QueryEscape(claim.AttemptID)+"&fence="+fmt.Sprint(claim.Fence), nil, "")
		if err != nil {
			s.setLease(nil)
			return nil
		}
		defer r.Body.Close()
		var lease observationLease
		if r.StatusCode == 200 && json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&lease) == nil && lease.Generation != 0 && lease.Boot != "" {
			lease.expires = time.Now().Add(3 * time.Second)
			s.setLease(&lease)
			return &lease
		}
		s.setLease(nil)
		return nil
	}
	go func() {
		if !fresh {
			refresh(ctx)
		}
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case admitted := <-s.admit:
				fresh = false
				admitted.result <- refresh(admitted.ctx)
			case <-ticker.C:
				if !fresh {
					refresh(ctx)
					s.flushGap(ctx, c, claim, path)
				}
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.lease = nil
			s.closed = true
			pending := s.queue
			s.queue = nil
			s.mu.Unlock()
			for _, item := range pending {
				diagnostics.Record("runner", "run_ended_queued", claim.RunID, item.typ, 0)
			}
			return
		case <-s.wake:
			s.mu.Lock()
			if len(s.queue) == 0 {
				s.mu.Unlock()
				continue
			}
			item := s.queue[0]
			s.queue[0] = observationItem{}
			s.queue = s.queue[1:]
			if len(s.queue) > 0 {
				select {
				case s.wake <- struct{}{}:
				default:
				}
			}
			s.mu.Unlock()
			fields := map[string]any{"boot": item.lease.Boot, "generation": item.lease.Generation, "attempt_id": claim.AttemptID, "fence": claim.Fence, "call_id": item.call, "source": item.source, "type": item.typ, "text": item.text, "truncated": item.truncated}
			if item.conversationStart && item.lease.ConversationMetadata {
				fields["conversation_start"] = true
			}
			body, err := json.Marshal(fields)
			if err != nil {
				continue
			}
			requestCtx, cancel := context.WithCancel(ctx)
			r, err := c.request(requestCtx, http.MethodPost, path, body, "")
			if err == nil {
				r.Body.Close()
			}
			if err != nil || r.StatusCode != http.StatusNoContent {
				recordObservationUploadFailure(requestCtx, claim.RunID, item.typ, r, err)
				s.mu.Lock()
				s.recordGapLocked(&item.lease, item.source, observationUploadLoss)
				s.mu.Unlock()
			}
			cancel()
		}
	}
}

func (s *observationSender) setLease(lease *observationLease) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.lease = lease
	}
}

func recordObservationUploadFailure(ctx context.Context, runID, typ string, response *http.Response, err error) {
	if err == nil {
		diagnostics.Record("runner", "http_rejected", runID, typ, response.StatusCode)
		return
	}
	// Normal run shutdown is not a network failure.
	if errors.Is(ctx.Err(), context.Canceled) {
		diagnostics.Record("runner", "upload_canceled", runID, typ, 0)
		return
	}
	reason := "network"
	var timeout interface{ Timeout() bool }
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		reason = "upload_timeout"
	}
	diagnostics.Record("runner", reason, runID, typ, 0)
}

func (s *observationSender) recordGapLocked(lease *observationLease, source, reason string) {
	if current := s.lease; s.closed || !sameLease(current, lease) || !validObservationLease(current) {
		return
	}
	if s.gaps == nil {
		s.gaps = make(map[observationGap]*observationLease)
	}
	copy := *lease
	s.gaps[observationGap{source: source, reason: reason}] = &copy
}

// Retry at most once per loop iteration, and only while the same checked lease is valid.
func (s *observationSender) flushGap(ctx context.Context, c *ControlClient, claim contracts.JobClaim, path string) {
	s.mu.Lock()
	current := s.lease
	pending := make(map[observationGap]*observationLease, len(s.gaps))
	for key, gap := range s.gaps {
		if sameLease(gap, current) && validObservationLease(current) {
			pending[key] = gap
		} else {
			delete(s.gaps, key)
		}
	}
	s.mu.Unlock()
	for key, gap := range pending {
		s.uploadGap(ctx, c, claim, path, current, key, gap)
	}
}

func (s *observationSender) uploadGap(ctx context.Context, c *ControlClient, claim contracts.JobClaim, path string, current *observationLease, key observationGap, gap *observationLease) {
	fields := map[string]any{"boot": gap.Boot, "generation": gap.Generation, "attempt_id": claim.AttemptID, "fence": claim.Fence, "call_id": fmt.Sprintf("%064x", 0), "source": key.source, "type": "gap"}
	if current.SupportsScopedGaps {
		fields["reason"] = key.reason
	}
	body, _ := json.Marshal(fields)
	requestCtx, cancel := context.WithTimeout(ctx, time.Second)
	r, err := c.request(requestCtx, http.MethodPost, path, body, "")
	if err == nil {
		r.Body.Close()
		if r.StatusCode >= 200 && r.StatusCode < 300 {
			s.mu.Lock()
			if s.gaps[key] == gap {
				delete(s.gaps, key)
			}
			s.mu.Unlock()
		}
	}
	if err != nil || r.StatusCode < 200 || r.StatusCode >= 300 {
		recordObservationUploadFailure(requestCtx, claim.RunID, "gap", r, err)
	}
	cancel()
}

func observeModel(ctx context.Context, session, typ, key, text string) {
	observeModelEvent(ctx, session, typ, key, text, false)
}

func observeNewSessionPrompt(ctx context.Context, session, key, text string) {
	observeModelEvent(ctx, session, "request", key, text, true)
}

func observationSource(ctx context.Context) string {
	if ctx.Value(rotationObservationKey{}) != nil {
		return "worker_rotation"
	}
	return "worker"
}

func observeModelEvent(ctx context.Context, session, typ, key, text string, conversationStart bool) {
	s, ok := ctx.Value(observationKey{}).(*observationSender)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enqueueLocked(s.lease, observationSource(ctx), session, typ, key, text, conversationStart)
}

func observeFreshInitialPrompt(ctx context.Context, admitted *observationLease, session, text string) {
	s, _ := ctx.Value(observationKey{}).(*observationSender)
	if s == nil || admitted == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.lease
	if s.closed || !sameLease(admitted, current) || !validObservationLease(current) {
		return
	}
	if s.baselines == nil {
		s.baselines = make(map[string]pollBaseline)
	}
	s.baselines[session] = pollBaseline{boot: current.Boot, generation: current.Generation, fresh: true}
	s.enqueueLocked(current, "worker", session, "request", "initial", text, true)
}

func (s *observationSender) enqueueLocked(lease *observationLease, source, session, typ, key, text string, conversationStart bool) {
	if s.closed || !validObservationLease(lease) {
		return
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%s\x00%s", lease.Boot, lease.Generation, source, session, typ, key)))
	id := hex.EncodeToString(digest[:])
	text, truncated := redactObservation(text, s.secrets)
	call := sha256.Sum256([]byte(session))
	if s.seen[id] {
		return
	}
	if s.seen == nil {
		s.seen = make(map[string]bool)
	}
	s.queue = append(s.queue, observationItem{lease: *lease, source: source, typ: typ, call: hex.EncodeToString(call[:]), text: text, truncated: truncated, conversationStart: conversationStart})
	s.seen[id] = true
	if s.wake != nil {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func observeMessages(ctx context.Context, session string, messages []opencode.Message) {
	s, ok := ctx.Value(observationKey{}).(*observationSender)
	if !ok {
		return
	}
	source := observationSource(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	lease := s.lease
	if s.closed || !validObservationLease(lease) {
		return
	}
	if s.baselines == nil {
		s.baselines = make(map[string]pollBaseline)
	}
	baseline, exists := s.baselines[session]
	if !exists || baseline.boot != lease.Boot || baseline.generation != lease.Generation {
		baseline = pollBaseline{boot: lease.Boot, generation: lease.Generation, since: time.Now(), blocked: make(map[string]bool)}
		uncertain := false
		for _, m := range messages {
			if observationMessageRole(m) != "assistant" {
				continue
			}
			uncertain = true
			id := m.ID
			if id == "" {
				id = m.Info.ID
			}
			if id != "" {
				baseline.blocked[id] = true
			}
		}
		s.baselines[session] = baseline
		if uncertain {
			diagnostics.Record("runner", pollBaselineUnknown, s.runID, "gap", 0)
			s.recordGapLocked(lease, source, pollBaselineUnknown)
		}
		return
	}
	for _, m := range messages {
		if observationMessageRole(m) != "assistant" {
			continue
		}
		id := m.ID
		if id == "" {
			id = m.Info.ID
		}
		if id == "" {
			continue
		}
		created := m.Time.Created
		if created == 0 {
			created = m.Info.Time.Created
		}
		createdAt := time.UnixMilli(created)
		if !baseline.fresh && (baseline.blocked[id] || created <= 0 || !createdAt.After(baseline.since)) {
			continue
		}
		if m.Text != "" {
			s.enqueueLocked(lease, source, session, "response", id+"\x00"+m.Text, m.Text, false)
		}
		parts := m.Parts
		if len(parts) == 0 {
			parts = m.Content
		}
		for _, part := range parts {
			typ, _ := part["type"].(string)
			if typ == "text" {
				if text, ok := part["text"].(string); ok && text != "" {
					s.enqueueLocked(lease, source, session, "response", id+"\x00"+text, text, false)
				}
			}
			if typ == "tool" { // Never forward tool arguments, output, title, or raw errors.
				name, _ := part["tool"].(string)
				if name != "" && observationToolPattern.MatchString(name) {
					s.enqueueLocked(lease, source, session, "tool_call", id+"\x00"+name, name, false)
				}
			}
		}
	}
}

var observationToolPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

func observationMessageRole(m opencode.Message) string {
	if m.Type != "" {
		return m.Type
	}
	return m.Info.Role
}
