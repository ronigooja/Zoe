package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ronigooja/Zoe/internal/agents/opencode"
)

func TestOpenCodeRuntimeCreateUsesDefaultPermissions(t *testing.T) {
	for _, agent := range []string{"zoe-worker", "zoe-steward", "zoe-super"} {
		t.Run(agent, func(t *testing.T) {
			spec := RuntimeSpec{RunID: "run", Agent: agent, Model: "provider/model", Workspace: t.TempDir()}
			// Old journal data must not affect the request for a replacement session.
			if err := json.Unmarshal([]byte(`{"Permissions":[{"action":"*","resource":"*","effect":"allow"}]}`), &spec); err != nil {
				t.Fatal(err)
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				location, _ := body["location"].(map[string]any)
				if body["agent"] != agent || location["directory"] != spec.Workspace {
					t.Errorf("agent or location changed: %v", body)
				}
				model, _ := body["model"].(map[string]any)
				if model["id"] != "model" || model["providerID"] != "provider" {
					t.Errorf("model=%v", model)
				}
				if _, exists := body["permissions"]; exists {
					t.Errorf("Worker request must omit permissions: %v", body)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": opencode.Session{ID: "session"}})
			}))
			defer s.Close()
			r := OpenCodeRuntime{BaseURL: s.URL, Password: "password"}
			if _, err := r.Create(context.Background(), spec); err != nil {
				t.Fatal(err)
			}
		})
	}
}
