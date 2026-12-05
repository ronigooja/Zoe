package ops

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ronigooja/Zoe/internal/modelclient"
)

func menuModelPrefix(kind string) (string, error) {
	switch kind {
	case "Register", "Compact", "Steward", "UI_Controller":
		return "ZOE_" + strings.ToUpper(kind), nil
	default:
		return "", errors.New("model kind must be Register, Compact, Steward, or UI_Controller")
	}
}

func menuModelTimeoutBounds(kind string) (def, min, max int) {
	switch kind {
	case "UI_Controller":
		return 30000, 500, 120000
	case "Compact":
		return 600000, 5000, 600000
	case "Steward":
		return 30000, 200, 60000
	default:
		return 30000, 500, 60000
	}
}

func menuModelTimeout(kind string, c ModelConfig) (time.Duration, error) {
	prefix, err := menuModelPrefix(kind)
	if err != nil {
		return 0, err
	}
	def, min, max := menuModelTimeoutBounds(kind)
	return modelclient.Timeout(prefix, func(string) string { return c.TimeoutMS }, def, min, max)
}

func TestMenuModel(ctx context.Context, c ModelConfig, kind string, h *http.Client, style string) (ModelProbeResult, error) {
	r := ModelProbeResult{}
	prefix, err := menuModelPrefix(kind)
	if err != nil {
		return r, err
	}
	c, err = c.Normalized()
	if err != nil {
		r.Category = "invalid_configuration"
		return r, err
	}
	if c.APIStyle != "" {
		style = c.APIStyle
	}
	if style == "" {
		style = "responses"
	}
	r.Style = style
	if err := ValidateModelKeyReadable(c.SecretPath); err != nil {
		r.Category = "credential_unavailable"
		return r, err
	}
	timeout, err := menuModelTimeout(kind, c)
	if err != nil {
		r.Category = "invalid_configuration"
		return r, err
	}
	env := map[string]string{prefix + "_BASE_URL": c.BaseURL, prefix + "_MODEL": c.Model, prefix + "_API_KEY_FILE": c.SecretPath, prefix + "_REASONING_EFFORT": c.ReasoningEffort, prefix + "_THINKING": c.Thinking, prefix + "_TIMEOUT_MS": c.TimeoutMS}
	key, err := os.ReadFile(c.SecretPath)
	if err != nil || !validToken(strings.TrimSpace(string(key))) {
		r.Category = "credential_unavailable"
		return r, errors.New("model credential is unavailable")
	}
	def, min, max := menuModelTimeoutBounds(kind)
	client, err := modelclient.FromEnv(prefix, func(key string) string { return env[key] }, func(string) ([]byte, error) { return key, nil }, def, min, max)
	if err == nil {
		err = client.SetStyle(style)
	}
	if err != nil {
		r.Category = "invalid_configuration"
		return r, err
	}
	httpClient := probeHTTP(h, timeout)
	transport := httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	wire := &modelProbeTransport{base: transport}
	httpClient.Transport = wire
	client.SetHTTPClient(httpClient)
	start := time.Now()
	text, err := client.Complete(ctx, "Connectivity test.", probeInput)
	r.Latency, r.HTTPStatus = time.Since(start), wire.status
	switch {
	case wire.status >= 300:
		r.Category = probeHTTPFailure(wire.status, wire.modelMissing)
	case err != nil || strings.TrimSpace(text) == "":
		r.Category = probeFailure(err)
	default:
		return r, nil
	}
	return r, probeError(kind, ProbeResult{HTTPStatus: r.HTTPStatus, ErrorCategory: r.Category})
}

type modelProbeTransport struct {
	base         http.RoundTripper
	status       int
	modelMissing bool
}

func (p *modelProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.GetBody = nil
	resp, err := p.base.RoundTrip(req)
	if err == nil {
		p.status = resp.StatusCode
		if p.status >= 400 && p.status < 500 && p.status != 401 && p.status != 403 {
			p.modelMissing = probeModelMissing(resp.Body)
		}
	}
	return resp, err
}
