package ops

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteSecretAtomicPrivateAndReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "token")
	if err := WriteSecretAtomic(path, []byte("old-token")); err != nil {
		t.Fatal(err)
	}
	if err := WriteSecretAtomic(path, []byte("new-token")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
	got, _ := os.ReadFile(path)
	if string(got) != "new-token" {
		t.Fatalf("secret = %q", got)
	}
}

func TestWriteRunnerEnvAtomicDoesNotIncludeSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zoe-runner.env")
	c := ProviderConfig{BaseURL: "http://127.0.0.1:18080/v1", Model: "gpt-test", SecretPath: "/tmp/secret"}
	if err := WriteRunnerEnvAtomic(path, c); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	s := string(got)
	for _, want := range []string{"ZOE_OPENCODE_PROVIDER_BASE_URL=", "ZOE_OPENCODE_PROVIDER_KEY_FILE=", "ZOE_OPENCODE_MODEL="} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s", want)
		}
	}
	if strings.Contains(s, "token") {
		t.Fatal("secret leaked into env")
	}
}

func TestProbeCategoriesAndModel(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		want      string
		available bool
	}{
		{"auth", http.StatusUnauthorized, `{}`, "authentication_failed", false},
		{"missing", http.StatusNotFound, `{"error":{"code":"model_not_found"}}`, "model_unavailable", false},
		{"wrong endpoint", http.StatusNotFound, `{}`, "provider_http_error", false},
		{"ok", http.StatusOK, chatProbeFixture, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer secret" || r.URL.Path != "/chat/completions" || r.Method != http.MethodPost {
					t.Error("wrong authorization or endpoint")
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			secret := filepath.Join(t.TempDir(), "token")
			if err := WriteSecretAtomic(secret, []byte("secret")); err != nil {
				t.Fatal(err)
			}
			result := Probe(context.Background(), ProviderConfig{BaseURL: server.URL, Model: "gpt-test", SecretPath: secret}, server.Client())
			if result.ErrorCategory != tt.want || result.ModelAvailable != tt.available {
				t.Fatalf("result=%+v", result)
			}
		})
	}
}

func TestProbeMatchesOpenCodeProviderPrefix(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string
			Effort string `json:"reasoning_effort"`
			Stream bool
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "org/model" || body.Effort != "medium" || !body.Stream {
			t.Errorf("wrong Worker request: %+v, %v", body, err)
		}
		_, _ = w.Write([]byte(chatProbeFixture))
	}))
	defer server.Close()
	result := Probe(context.Background(), ProviderConfig{BaseURL: server.URL, Model: "cliproxyapi/org/model", ReasoningEffort: "medium", Secret: "secret"}, server.Client())
	if !result.OK() {
		t.Fatalf("result=%+v", result)
	}
}

const chatProbeFixture = "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

func TestProviderProbeOnlyGeneration(t *testing.T) {
	for _, status := range []int{200, 401, 403, 429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var paths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.Method+" "+r.URL.Path)
				if r.URL.Path == "/models" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(chatProbeFixture))
			}))
			defer server.Close()
			result := Probe(context.Background(), ProviderConfig{BaseURL: server.URL, Model: "model", Secret: "fixture"}, server.Client())
			want := ""
			if status == 401 || status == 403 {
				want = "authentication_failed"
			} else if status != 200 {
				want = "provider_http_error"
			}
			if result.ErrorCategory != want || len(paths) != 1 || paths[0] != "POST /chat/completions" {
				t.Fatalf("result=%+v paths=%v", result, paths)
			}
		})
	}
}

func TestProbeInvalidConfigurationIncludesSafeReason(t *testing.T) {
	result := Probe(context.Background(), ProviderConfig{BaseURL: "https://gateway.example/v1?secret=do-not-leak", Model: "gpt-test", Secret: "secret"}, nil)
	if result.ErrorCategory != "invalid_configuration" || !strings.Contains(result.ErrorReason, "without credentials") || strings.Contains(result.ErrorReason, "do-not-leak") {
		t.Fatalf("result=%+v", result)
	}
}

func TestReadSecretDoesNotEchoValue(t *testing.T) {
	var prompt strings.Builder
	secret, err := ReadSecret(&prompt, func() ([]byte, error) { return []byte(" hidden-token \n"), nil })
	if err != nil || string(secret) != "hidden-token" {
		t.Fatalf("secret=%q err=%v", secret, err)
	}
	if strings.Contains(prompt.String(), "hidden-token") {
		t.Fatal("prompt leaked token")
	}
}
