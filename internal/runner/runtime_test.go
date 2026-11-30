package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ronigooja/Zoe/internal/agents/opencode"
)

func TestOpenCodeRuntimeCreateUsesDefaultPermissions(t *testing.T) {
	for _, agent := range []string{"zoe-worker", "zoe-steward", "zoe-super"} {
		t.Run(agent, func(t *testing.T) {
			spec := RuntimeSpec{RunID: "run", Agent: agent, Model: "provider/model", Workspace: t.TempDir()}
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

func TestOpenCodeRuntimeCompletionChecksNativeFormsWithoutToolPermissions(t *testing.T) {
	var calls []string
	var mu sync.Mutex
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := r.Method + " " + r.URL.Path
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		var data any
		switch call {
		case "POST /api/session":
			data = opencode.Session{ID: "session"}
		case "POST /api/session/session/prompt", "POST /api/session/session/interrupt":
			w.WriteHeader(http.StatusNoContent)
			return
		case "GET /api/session/active":
			data = map[string]any{}
		case "GET /api/session/session/message":
			data = completedToolRun(0)
		case "GET /api/session/session/form":
			data = []opencode.FormRequest{}
		default:
			t.Errorf("unexpected runtime call %s", call)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer s.Close()
	c := &controlFake{}
	e := testEngine(t, nil, c, openTestJournal(t))
	e.Runtime = OpenCodeRuntime{BaseURL: s.URL, Password: "password"}
	if err := e.Process(testContext(t), testClaim()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	formCalls := 0
	for _, call := range calls {
		if call == "GET /api/session/session/form" {
			formCalls++
		}
	}
	if formCalls != 2 || kinds(c) != "dispatch_started,dispatch_bound,result,runtime_terminated" {
		t.Fatalf("calls=%v observations=%s", calls, kinds(c))
	}
}
