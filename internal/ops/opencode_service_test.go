package ops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRenderedOpenCodeConfigInheritsPermissionsExceptForRotationSummary(t *testing.T) {
	d := t.TempDir()
	if err := os.MkdirAll(filepath.Join(d, "system"), 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(d, "root")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "zoe-runner.env"), []byte("ZOE_OPENCODE_MODEL=provider/model\n"), 0600); err != nil {
		t.Fatal(err)
	}
	o := LifecycleOptions{Root: root, DataRoot: d}
	if err := renderOpenCodeConfig(o); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(d, "opencode", "xdg-config", "opencode", "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if enabled, ok := cfg["websearch"].(bool); !ok || enabled {
		t.Fatalf("web search must be disabled so no provider consent form is requested: %v", cfg["websearch"])
	}
	agents := cfg["agents"].(map[string]any)
	for _, id := range []string{"zoe-worker", "zoe-steward", "zoe-super"} {
		agent := agents[id].(map[string]any)
		if system, ok := agent["system"].(string); !ok || system == "" || agent["model"] != "provider/model" {
			t.Fatalf("agent %s: %v", id, agent)
		} else if strings.Contains(system, "tools.zoe.clarify") != (id == "zoe-worker" || id == "zoe-steward") {
			t.Fatalf("agent %s has unexpected clarification instruction: %s", id, system)
		}
		for _, key := range []string{"permission", "permissions"} {
			if _, exists := agent[key]; exists {
				t.Fatalf("agent %s must omit %s: %v", id, key, agent)
			}
		}
	}
	summary := agents["zoe-rotation-summary"].(map[string]any)
	if summary["system"] == "" || summary["model"] != "provider/model" {
		t.Fatalf("rotation summarizer agent=%v", summary)
	}
	if _, exists := summary["permission"]; exists {
		t.Fatalf("rotation summarizer has invalid singular permission key: %v", summary["permission"])
	}
	permissions, ok := summary["permissions"].([]any)
	if !ok || len(permissions) != 1 {
		t.Fatalf("rotation summarizer permissions=%v", summary["permissions"])
	}
	rule, ok := permissions[0].(map[string]any)
	if !ok || rule["action"] != "*" || rule["resource"] != "*" || rule["effect"] != "deny" {
		t.Fatalf("rotation summarizer permissions=%v", permissions)
	}
	for _, key := range []string{"permission", "permissions"} {
		if _, exists := cfg[key]; exists {
			t.Fatalf("OpenCode config must omit global %s: %v", key, cfg[key])
		}
	}
}

func TestRenderedOpenCodeProviderAPIKeyUsesEnvironmentSubstitution(t *testing.T) {
	o, _ := catalogOptions(t)
	const syntheticKey = "fixture-only-provider-key-never-render"
	t.Setenv("ZOE_PROVIDER_KEY", syntheticKey)
	secretPath := filepath.Join(o.Root, "provider-key")
	if err := os.WriteFile(secretPath, []byte(syntheticKey), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteRunnerEnvAtomic(filepath.Join(o.Root, "zoe-runner.env"), ProviderConfig{
		BaseURL: "https://provider.example.test/v1", Model: "cliproxyapi/model", ReasoningEffort: "high", SecretPath: secretPath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := persistProviderModels(o, "cliproxyapi", []ProviderModelMetadata{
		{ID: "model", Name: "Selected", Limit: ModelLimit{Context: 100, Input: 80, Output: 20}},
		{ID: "other", Name: "Other"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := renderOpenCodeConfig(o); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(openCodeConfigPath(o))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), syntheticKey) || strings.Contains(string(b), secretPath) {
		t.Fatal("generated config contains credential material or its file path")
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(`{
		"name": "cliproxyapi",
		"env": ["ZOE_PROVIDER_KEY"],
		"package": "@opencode/ai/providers/openai-compatible",
		"settings": {"baseURL": "https://provider.example.test/v1", "apiKey": "{env:ZOE_PROVIDER_KEY}"},
		"models": {
			"model": {"name": "Selected", "limit": {"context": 100, "input": 80, "output": 20}, "settings": {"reasoningEffort": "high"}},
			"other": {"name": "Other"}
		}
	}`), &want); err != nil {
		t.Fatal(err)
	}
	got := cfg["providers"].(map[string]any)["cliproxyapi"]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("provider binding or metadata mismatch: got %v want %v", got, want)
	}
}

func TestScraplingSettingsPrecedenceAndValidation(t *testing.T) {
	s, err := ParseScraplingSettings(map[string]string{})
	if err != nil || s.Mode != "off" {
		t.Fatalf("off: %#v %v", s, err)
	}
	s, err = ParseScraplingSettings(map[string]string{"ZOE_SCRAPLING_URL": "http://scraper:8000/mcp"})
	if err != nil || s.Mode != "remote" {
		t.Fatalf("implicit remote: %#v %v", s, err)
	}
	for _, raw := range []string{"ftp://host/mcp", "http:///mcp", "http://user:pass@host/mcp"} {
		if _, err := ParseScraplingSettings(map[string]string{"ZOE_SCRAPLING_MODE": "remote", "ZOE_SCRAPLING_URL": raw}); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	if _, err := ParseScraplingSettings(map[string]string{"ZOE_SCRAPLING_MODE": "local", "ZOE_SCRAPLING_URL": "http://host/mcp"}); err == nil {
		t.Fatal("local accepted remote URL")
	}
}

func TestDeploymentProfilesOmitToolPolicyAndPreserveRuntimeBoundaries(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "zoe-runner.env"), []byte("ZOE_OPENCODE_MODEL=provider/model\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := ReleaseManifest{Images: map[string]ReleaseImage{
		"zoe-server":        {Ref: "ghcr.io/test/server", Digest: "sha256:" + strings.Repeat("1", 64)},
		"zoe-memory-worker": {Ref: "ghcr.io/test/memory", Digest: "sha256:" + strings.Repeat("2", 64)},
	}}
	if err := (Manager{}).writeDeploymentFiles(LifecycleOptions{Root: root, DataRoot: data, OptRoot: t.TempDir()}, manifest); err != nil {
		t.Fatal(err)
	}
	values, err := readEnv(filepath.Join(root, "zoe-stack.env"))
	if err != nil {
		t.Fatal(err)
	}
	var configured map[string]map[string]any
	if err := json.Unmarshal([]byte(values["ZOE_RUNTIME_PROFILES"]), &configured); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"worker", "zoe-worker", "zoe-super", "zoe-steward"} {
		agent, role := id, "worker"
		if id == "worker" {
			agent = "zoe-worker"
		} else if id == "zoe-super" {
			role = "super"
		}
		want := map[string]any{
			"id": id, "harness": "opencode", "runtime_route_id": "opencode", "model_route_id": "default",
			"role": role, "agent": agent, "isolation_policy": "opencode-workspace-write-v1",
			"capability_ids": []any{"workspace.read", "workspace.write", "external.read"}, "scopes": []any{"workspace"},
		}
		for key, value := range want {
			if !reflect.DeepEqual(configured[id][key], value) {
				t.Errorf("deployment profile %s %s = %v, want %v", id, key, configured[id][key], value)
			}
		}
		for _, key := range []string{"permission_tier", "permission_rules"} {
			if _, exists := configured[id][key]; exists {
				t.Errorf("deployment profile %s includes %s", id, key)
			}
		}
	}
	var routes map[string]map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readEnvValue(filepath.Join(root, "zoe-runner.env"), "ZOE_RUNNER_ROUTES")), &routes); err != nil {
		t.Fatal(err)
	}
	for id, route := range routes {
		if _, exists := route["approval_mode"]; exists {
			t.Errorf("deployment route %s includes approval_mode", id)
		}
	}
}

func TestRenderedScraplingRemoteUsesFileSubstitutionWithoutToken(t *testing.T) {
	d := t.TempDir()
	root := filepath.Join(d, "root")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	const token = "never-render-this-token"
	if err := os.WriteFile(filepath.Join(root, "token"), []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	env := "ZOE_OPENCODE_MODEL=provider/model\nZOE_SCRAPLING_MODE=remote\nZOE_SCRAPLING_URL=http://scraper:8000/mcp\nZOE_SCRAPLING_TOKEN_FILE=" + filepath.Join(root, "token") + "\n"
	if err := os.WriteFile(filepath.Join(root, "zoe-runner.env"), []byte(env), 0600); err != nil {
		t.Fatal(err)
	}
	if err := renderOpenCodeConfig(LifecycleOptions{Root: root, DataRoot: d, OptRoot: filepath.Join(d, "opt")}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(d, "opencode", "xdg-config", "opencode", "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), token) || !strings.Contains(string(b), "{file:"+filepath.Join(root, "token")+"}") {
		t.Fatalf("unsafe config: %s", b)
	}
}

func TestRenderedScraplingLocalStdioAndOff(t *testing.T) {
	d := t.TempDir()
	root := filepath.Join(d, "root")
	opt := filepath.Join(d, "opt")
	bin := filepath.Join(opt, "scrapling", ScraplingVersion, "venv", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "scrapling-mcp"), []byte("x"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "zoe-runner.env"), []byte("ZOE_OPENCODE_MODEL=provider/model\nZOE_SCRAPLING_MODE=local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := renderOpenCodeConfig(LifecycleOptions{Root: root, DataRoot: d, OptRoot: opt}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(d, "opencode", "xdg-config", "opencode", "opencode.json"))
	if !strings.Contains(string(b), "scrapling-mcp") {
		t.Fatalf("local MCP missing: %s", b)
	}
	if !strings.Contains(string(b), `"zoe-client"`) || !strings.Contains(string(b), filepath.Join(opt, "releases", "current", "bin", "zoe-client-mcp")) {
		t.Fatal("fixed local zoe-client MCP is missing")
	}
	if err := os.WriteFile(filepath.Join(root, "zoe-runner.env"), []byte("ZOE_OPENCODE_MODEL=provider/model\nZOE_SCRAPLING_MODE=off\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := renderOpenCodeConfig(LifecycleOptions{Root: root, DataRoot: d, OptRoot: opt}); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(d, "opencode", "xdg-config", "opencode", "opencode.json"))
	if strings.Contains(string(b), "scrapling") {
		t.Fatalf("off still rendered: %s", b)
	}
	if !strings.Contains(string(b), `"zoe-client"`) {
		t.Fatal("disabling Scrapling removed zoe-client")
	}
}

func TestScraplingWheelPinAndTokenFingerprint(t *testing.T) {
	if err := ValidateScraplingWheel(ScraplingVersion, "366f0ec9f1e7e998900e6c5e3a4063ea34062326394ced64e5c389b690572726"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateScraplingWheel(ScraplingVersion, "bad"); err == nil {
		t.Fatal("accepted checksum mismatch")
	}
	d := t.TempDir()
	token := filepath.Join(d, "token")
	if err := os.WriteFile(token, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	s := ScraplingSettings{Mode: "remote", TokenFile: token}
	first := string(scraplingTokenFingerprint(s))
	if first == "" {
		t.Fatal("missing fingerprint")
	}
	if err := os.WriteFile(token, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if first == string(scraplingTokenFingerprint(s)) {
		t.Fatal("token change did not change fingerprint")
	}
}

func TestLocalScraplingInstallerSkipsExistingAndReportsChecksumFailure(t *testing.T) {
	d := t.TempDir()
	o := LifecycleOptions{OptRoot: d}
	bin := filepath.Join(d, "scrapling", ScraplingVersion, "venv", "bin", "scrapling-mcp")
	if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("installed"), 0700); err != nil {
		t.Fatal(err)
	}
	calls := 0
	m := NewManager(func(context.Context, string, ...string) ([]byte, error) { calls++; return nil, nil })
	if err := m.ensureLocalScrapling(context.Background(), o, map[string]string{"ZOE_SCRAPLING_MODE": "local"}); err != nil || calls != 0 {
		t.Fatalf("existing install err=%v calls=%d", err, calls)
	}
	os.Remove(bin)
	m = NewManager(func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "dpkg-query" {
			return nil, errors.New("missing")
		}
		if name == "apt-get" && len(args) > 0 && args[0] == "update" {
			return nil, nil
		}
		if name == "env" {
			return nil, nil
		}
		if name == "python3" && len(args) >= 3 && args[0] == "-m" && args[1] == "venv" {
			return nil, nil
		}
		if name == "python3" && len(args) >= 3 && args[1] == "pip" {
			return nil, nil
		}
		if strings.HasSuffix(name, "/pip") && len(args) > 0 && args[0] == "install" {
			return nil, nil
		}
		return nil, nil
	})
	if err := m.ensureLocalScrapling(context.Background(), o, map[string]string{"ZOE_SCRAPLING_MODE": "local"}); err == nil || !strings.Contains(err.Error(), "wheel download missing") {
		t.Fatalf("expected wheel failure, got %v", err)
	}
}

func TestLocalScraplingInstallerFailureIsWarningOnly(t *testing.T) {
	d := t.TempDir()
	o := LifecycleOptions{OptRoot: d, Out: new(strings.Builder)}
	m := NewManager(func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("install failed") })
	if err := m.ensureLocalScrapling(context.Background(), o, map[string]string{"ZOE_SCRAPLING_MODE": "local"}); err == nil {
		t.Fatal("expected installer error")
	}
	if _, _, err := scraplingMCPEntry(ScraplingSettings{Mode: "local"}, d); err != nil {
		t.Fatal(err)
	}
}

func TestOpenCodeVersionOutput(t *testing.T) {
	tests := []struct {
		name, output string
		valid        bool
	}{
		{"upstream", "opencode v2.2.5", true},
		{"fork", "opencode v2.2.5-ronigooja.2", true},
		{"empty", "", false}, {"garbage", "garbage", false},
		{"multiline", "opencode v2.2.5\nnoise", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewManager(func(context.Context, string, ...string) ([]byte, error) { return []byte(tt.output), nil })
			err := m.checkOpenCodeVersion(context.Background(), LifecycleOptions{OpenCodeBinary: "opencode"})
			if (err == nil) != tt.valid {
				t.Fatalf("checkOpenCodeVersion(%q) error = %v", tt.output, err)
			}
		})
	}
}

func TestOpenCodeVersionCommandFailure(t *testing.T) {
	m := NewManager(func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("failed") })
	if err := m.checkOpenCodeVersion(context.Background(), LifecycleOptions{OpenCodeBinary: "opencode"}); err == nil || !strings.Contains(err.Error(), "cannot determine host OpenCode version") {
		t.Fatalf("error = %v", err)
	}
}
