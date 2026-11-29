package control

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
	"github.com/ronigooja/Zoe/internal/modelmonitor/diagnostics"
)

// A generation is meaningful only within the process which issued it.
var modelObservationBoot = func() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}()

type modelObservation struct {
	Boot              string `json:"boot"`
	Generation        uint64 `json:"generation"`
	Attempt           string `json:"attempt_id"`
	Fence             uint64 `json:"fence"`
	CallID            string `json:"call_id"`
	Type              string `json:"type"`
	Source            string `json:"source"`
	Reason            string `json:"reason,omitempty"`
	Text              string `json:"text,omitempty"`
	Truncated         bool   `json:"truncated,omitempty"`
	ConversationStart bool   `json:"conversation_start,omitempty"`
}

var modelObservationID = regexp.MustCompile(`^[a-f0-9]{64}$`)
var modelObservationTool = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
var modelObservationCredential = regexp.MustCompile(`(?i)(bearer\s+|(?:api[_-]?key|access[_-]?token|refresh[_-]?token|password|secret|authorization)\s*[:=]\s*["']?)[^\s"',;]+|\b(?:sk|ghp|github_pat)_[A-Za-z0-9_-]{8,}\b|\bsk-[A-Za-z0-9_-]{8,}\b`)

func validModelObservationReason(typ, reason string) bool {
	if reason == "" {
		return true
	}
	if typ != "gap" {
		return false
	}
	switch reason {
	case "poll_baseline_unknown", "upload_loss", "queue_full", "upload_timeout", "network", "http_rejected":
		return true
	default:
		return false
	}
}

func (s *Server) handleModelObservation(w http.ResponseWriter, r *http.Request) {
	p, ok := RunnerPrincipalFromContext(r.Context())
	if !ok || !HasRunnerScope(p, "runner:control:read") {
		if r.Method == http.MethodPost {
			diagnostics.Record("ingress", "forbidden", "", "", 403)
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var in modelObservation
	if r.Method == http.MethodGet {
		in.Attempt = r.URL.Query().Get("attempt_id")
		in.Fence, _ = strconv.ParseUint(r.URL.Query().Get("fence"), 10, 64)
	} else {
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if err := d.Decode(&in); err != nil {
			reason := "invalid_json"
			diagnostics.Record("ingress", reason, r.PathValue("run_id"), "", 400)
			http.Error(w, "invalid request", 400)
			return
		}
	}
	if in.Attempt == "" || in.Fence == 0 {
		if r.Method == http.MethodPost {
			diagnostics.Record("ingress", "invalid_assignment", r.PathValue("run_id"), in.Type, 400)
		}
		http.Error(w, "invalid request", 400)
		return
	}
	var runner, attempt string
	var fence uint64
	err := s.store.DB().QueryRowContext(r.Context(), `SELECT runner_id,attempt_id,fence FROM runs WHERE id=? AND status IN ('dispatching','active','uncertain')`, r.PathValue("run_id")).Scan(&runner, &attempt, &fence)
	if err != nil || runner != p.RunnerID || attempt != in.Attempt || fence != in.Fence {
		if r.Method == http.MethodPost {
			reason := "assignment_mismatch"
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				reason = "assignment_lookup_failed"
			}
			diagnostics.Record("ingress", reason, r.PathValue("run_id"), in.Type, 409)
		}
		http.Error(w, "assignment mismatch", 409)
		return
	}
	if r.Method == http.MethodGet {
		generation := modelmonitor.Generation()
		if modelObservationBoot == "" {
			generation = 0
		}
		writeJSON(w, http.StatusOK, map[string]any{"boot": modelObservationBoot, "generation": generation, "conversation_metadata": true, "scoped_gap_reason": true})
		return
	}
	if in.Boot == "" || in.Boot != modelObservationBoot || in.Generation == 0 || !modelObservationID.MatchString(in.CallID) || (in.Source != "worker" && in.Source != "worker_rotation") || (in.Type != "request" && in.Type != "response" && in.Type != "tool_call" && in.Type != "gap") || (in.Source == "worker_rotation" && in.Type == "tool_call") || (in.Type == "tool_call" && !modelObservationTool.MatchString(in.Text)) || (in.Type == "gap" && (in.Text != "" || in.Truncated)) || !validModelObservationReason(in.Type, in.Reason) {
		diagnostics.Record("ingress", "invalid_observation", r.PathValue("run_id"), in.Type, 400)
		http.Error(w, "invalid request", 400)
		return
	}
	if in.Type == "gap" {
		modelmonitor.GapForComponent(in.Generation, in.Source, in.Reason)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	for _, secret := range []string{s.cfg.RunnerToken, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")} {
		if secret != "" {
			in.Text = strings.ReplaceAll(in.Text, secret, "[redacted]")
		}
	}
	in.Text = modelObservationCredential.ReplaceAllString(in.Text, "[redacted]")
	payload, _ := json.Marshal(map[string]any{"origin": "opencode_observed", "not_provider_request": true, "text": in.Text})
	// Worker sessions can be replaced within the same run. A rotation-summary
	// request, on the other hand, uses its own standalone runtime session.
	conversationID := in.CallID
	if in.Source == "worker" {
		digest := sha256.Sum256([]byte(r.PathValue("run_id")))
		conversationID = hex.EncodeToString(digest[:])
	}
	// Worker observes prompt delivery and polled output, not provider context.
	modelmonitor.PublishFor(in.Generation, modelmonitor.Event{Component: in.Source, CallID: in.CallID, Time: time.Now().UTC(), Type: in.Type, Payload: payload, Truncated: in.Truncated,
		ConversationID: conversationID, ConversationStart: in.ConversationStart, Incomplete: in.Type == "request" || in.Type == "response"})
	w.WriteHeader(http.StatusNoContent)
}
