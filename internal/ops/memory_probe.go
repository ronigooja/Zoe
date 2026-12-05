package ops

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ronigooja/Zoe/internal/limits"
)

const probeInput = "Reply with OK."

func probeMemory(ctx context.Context, c MemoryConfig, h *http.Client) ProbeResult {
	c, err := c.Normalized()
	if err != nil {
		return ProbeResult{ErrorCategory: "invalid_configuration", ErrorReason: err.Error()}
	}
	body := map[string]any{
		"model": c.Model, "input": []map[string]string{{"role": "user", "content": probeInput}},
		"max_output_tokens": 256, "store": false,
	}
	name := strings.ToLower(c.Model)
	name = name[strings.LastIndexByte(name, '/')+1:]
	if strings.HasPrefix(name, "gpt-6") || strings.HasPrefix(name, "gpt-5.6") || strings.HasPrefix(name, "o1") || strings.HasPrefix(name, "o3") {
		effort := c.ReasoningEffort
		if effort == "" {
			effort = "medium"
		}
		body["reasoning"] = map[string]string{"effort": effort}
	} else {
		body["temperature"], body["top_p"] = 0.1, 1
	}
	return probeGeneration(ctx, c.BaseURL+"/responses", c.Model, c.SecretPath, c.Secret, body, h, responsesProbeText)
}

func Probe(ctx context.Context, c ProviderConfig, h *http.Client) ProbeResult {
	c, err := c.Normalized()
	if err != nil {
		return ProbeResult{Model: c.Model, ErrorCategory: "invalid_configuration", ErrorReason: err.Error()}
	}
	model := c.Model
	if _, id, qualified := strings.Cut(model, "/"); qualified {
		model = id
	}
	body := map[string]any{
		"model": model, "messages": []map[string]string{{"role": "user", "content": probeInput}},
		"stream": true, "stream_options": map[string]bool{"include_usage": true}, "max_tokens": 256,
	}
	if c.ReasoningEffort != "" {
		body["reasoning_effort"] = c.ReasoningEffort
	}
	return probeGeneration(ctx, c.BaseURL+"/chat/completions", c.Model, c.SecretPath, c.Secret, body, h, chatProbeText)
}

func probeHTTP(h *http.Client, timeout time.Duration) *http.Client {
	client := http.Client{}
	if h != nil {
		client = *h
	}
	if client.Timeout <= 0 || client.Timeout > timeout {
		client.Timeout = timeout
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func probeFailure(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return "timeout"
	case errors.As(err, &netErr):
		return "network_error"
	default:
		return "invalid_response"
	}
}

func probeHTTPFailure(status int, modelMissing bool) string {
	switch {
	case status == 401 || status == 403:
		return "authentication_failed"
	case modelMissing:
		return "model_unavailable"
	default:
		return "provider_http_error"
	}
}

func probeGeneration(ctx context.Context, endpoint, model, keyPath, secret string, body map[string]any, h *http.Client, read func(io.Reader) (bool, error)) ProbeResult {
	r := ProbeResult{Model: model}
	if secret == "" {
		b, err := os.ReadFile(keyPath)
		if err == nil {
			secret = string(b)
		}
	}
	if secret = strings.TrimSpace(secret); !validToken(secret) {
		r.ErrorCategory = "credential_unavailable"
		return r
	}
	data, err := json.Marshal(body)
	if err != nil {
		r.ErrorCategory = "request_error"
		return r
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		r.ErrorCategory = "request_error"
		return r
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	res, err := probeHTTP(h, 60*time.Second).Do(req)
	if err != nil {
		r.ErrorCategory = probeFailure(err)
		return r
	}
	defer res.Body.Close()
	r.HTTPStatus = res.StatusCode
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		status := res.StatusCode
		missing := status >= 400 && status < 500 && status != 401 && status != 403 && probeModelMissing(res.Body)
		r.ErrorCategory = probeHTTPFailure(status, missing)
		return r
	}
	r.ModelAvailable, err = read(io.LimitReader(res.Body, limits.Defaults().Int64("model_api_response_max_bytes")))
	if err != nil || !r.ModelAvailable {
		r.ErrorCategory = probeFailure(err)
	}
	return r
}
func probeModelMissing(body io.Reader) bool {
	var v struct{ Error struct{ Code string } }
	return json.NewDecoder(io.LimitReader(body, 8192)).Decode(&v) == nil && v.Error.Code == "model_not_found"
}

func responsesProbeText(body io.Reader) (bool, error) {
	var v struct {
		Status string
		Text   string `json:"output_text"`
		Output []struct {
			Type    string
			Content []struct{ Type, Text string }
		}
	}
	if err := json.NewDecoder(body).Decode(&v); err != nil {
		return false, err
	}
	if v.Status != "" && v.Status != "completed" {
		return false, nil
	}
	if strings.TrimSpace(v.Text) != "" {
		return true, nil
	}
	for _, item := range v.Output {
		for _, part := range item.Content {
			if item.Type == "message" && part.Type == "output_text" && strings.TrimSpace(part.Text) != "" {
				return true, nil
			}
		}
	}
	return false, nil
}

func chatProbeText(body io.Reader) (bool, error) {
	s := bufio.NewScanner(body)
	s.Buffer(make([]byte, 4096), 1<<20)
	text, finished := false, false
	for s.Scan() {
		data, ok := strings.CutPrefix(s.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return text && finished, nil
		}
		var chunk struct {
			Error   json.RawMessage
			Choices []struct {
				Finish string `json:"finish_reason"`
				Delta  struct{ Content string }
			}
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return false, err
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return false, nil
		}
		for _, choice := range chunk.Choices {
			text = text || strings.TrimSpace(choice.Delta.Content) != ""
			finished = finished || choice.Finish == "stop" || choice.Finish == "length"
		}
	}
	return text && finished && s.Err() == nil, s.Err()
}
