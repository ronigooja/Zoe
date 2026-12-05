package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ronigooja/Zoe/internal/ops"
)

// ConfigureMenuIO makes the interactive menu deterministic in tests and keeps
// secret input on the same shared line reader used by the subcommands.
type ConfigureMenuIO struct {
	Root         string
	In           io.Reader
	Out          io.Writer
	ErrOut       io.Writer
	PromptSecret func(io.Writer) ([]byte, error)
}

func configureMenuIO(root string, in io.Reader, out, errOut io.Writer) ConfigureMenuIO {
	return ConfigureMenuIO{Root: root, In: in, Out: out, ErrOut: errOut, PromptSecret: func(w io.Writer) ([]byte, error) {
		return readSecretInput(in, w)
	}}
}

func menuModel(m ConfigureMenuIO, kind string) error {
	independent := kind != "Memory"
	root := m.Root
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := ops.DiscoverDeployment(ctx, opsManager(), root)
	if err != nil {
		return err
	}
	var base, model, effort, thinking, keyPath string
	if independent {
		c, e := d.MenuModelConfig(kind)
		if e != nil {
			return e
		}
		base, model, effort, thinking, keyPath = c.BaseURL, c.Model, c.ReasoningEffort, c.Thinking, c.SecretPath
		if keyPath == "" {
			keyPath = filepath.Join(root, "secrets", strings.ToLower(kind)+"-api-key")
		}
	} else {
		c, e := d.MemoryConfig()
		if e != nil {
			return e
		}
		base, model, effort, keyPath = c.BaseURL, c.Model, c.ReasoningEffort, c.SecretPath
	}
	fmt.Fprintf(m.Out, "%s model configuration (Enter keeps current value)\n", kind)
	for {
		base, err = menuValue(m, "Base URL", base)
		if err != nil {
			return err
		}
		if err = ops.ValidateModelBaseURL(base); err != nil && independent {
			fmt.Fprintf(m.ErrOut, "%s Nothing was saved.\n", err)
			continue
		}
		break
	}
	model, err = menuValue(m, "Model", model)
	if err != nil {
		return err
	}
	for {
		effort, err = menuValue(m, "Reasoning effort (none/low/medium/high/max; empty keeps default)", effort)
		if err != nil {
			return err
		}
		if strings.TrimSpace(effort) != "" {
			if err := ops.ValidateReasoningEffort(effort); err != nil {
				fmt.Fprintf(m.ErrOut, "%s Nothing was saved.\n", err)
				continue
			}
		}
		break
	}
	if independent {
		for {
			thinking, err = menuValue(m, "Thinking (Enter = provider default, disabled = faster, enabled)", thinking)
			if err != nil {
				return err
			}
			if thinking != "" && thinking != "disabled" && thinking != "enabled" {
				fmt.Fprintf(m.ErrOut, "thinking must be disabled, enabled, or empty. Nothing was saved.\n")
				continue
			}
			break
		}
	}
	keyChoice, err := menuValue(m, "Key file (Enter uses current)", keyPath)
	if err != nil {
		return err
	}
	if keyChoice != "" {
		keyPath = keyChoice
	}
	if independent {
		if err := menuSaveModel(m, d, base, model, effort, thinking, keyPath, kind); err != nil {
			return err
		}
		return nil
	}
	return menuSaveMemory(m, d, base, model, effort, keyPath)
}

func menuValue(m ConfigureMenuIO, label, current string) (string, error) {
	if current != "" {
		fmt.Fprintf(m.Out, "%s [%s]: ", label, safeLabel(current))
	} else {
		fmt.Fprintf(m.Out, "%s: ", label)
	}
	v, err := inputLine(sharedInput(m.In))
	if err != nil {
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(m.Out, "Cancelled. Nothing was saved.")
		}
		return "", err
	}
	if strings.TrimSpace(v) == "" {
		return current, nil
	}
	return strings.TrimSpace(v), nil
}

func menuSaveModel(m ConfigureMenuIO, d ops.Deployment, base, model, effort, thinking, keyPath, kind string) error {
	if err := ops.ValidateReasoningEffort(effort); err != nil {
		return err
	}
	if err := ops.ValidateModelBaseURL(base); err != nil {
		return err
	}
	if strings.TrimSpace(model) == "" {
		return errors.New("model is required")
	}
	fmt.Fprint(m.Out, "API key (leave empty to keep current): ")
	secret, err := m.PromptSecret(m.Out)
	if err != nil {
		return err
	}
	defer func() {
		for i := range secret {
			secret[i] = 0
		}
	}()
	c, err := d.MenuModelConfig(kind)
	if err != nil {
		return err
	}
	c.BaseURL, c.Model, c.ReasoningEffort, c.Thinking, c.SecretPath = base, model, effort, thinking, keyPath
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := opsManager().ConfigureMenuModel(ctx, d, c, kind, secret); err != nil {
		return err
	}
	fmt.Fprintln(m.Out, "Saved. Zoe server reloaded. Model not tested.")
	test, err := confirmModelTest(m)
	if err != nil || !test {
		return err
	}
	return sendMenuModelTest(m.Out, c, kind, "")
}

func menuSaveMemory(m ConfigureMenuIO, d ops.Deployment, base, model, effort, keyPath string) error {
	if err := ops.ValidateReasoningEffort(effort); err != nil {
		return err
	}
	if err := ops.ValidateModelBaseURL(base); err != nil {
		return err
	}
	if strings.TrimSpace(model) == "" {
		return errors.New("memory model is required")
	}
	provider, err := d.ProviderConfig()
	if err != nil {
		return err
	}
	fmt.Fprint(m.Out, "API key (leave empty to keep current): ")
	secret, err := m.PromptSecret(m.Out)
	if err != nil {
		return err
	}
	cfg := ops.MemoryConfig{BaseURL: base, Model: model, ReasoningEffort: effort, SecretPath: keyPath}
	if len(secret) > 0 {
		cfg.Secret = strings.TrimSpace(string(secret))
		for i := range secret {
			secret[i] = 0
		}
	} else {
		if err := ops.ValidateKeyFile(keyPath); err != nil {
			return err
		}
		key, readErr := os.ReadFile(keyPath)
		if readErr != nil {
			return errors.New("key file is unavailable")
		}
		cfg.Secret = strings.TrimSpace(string(key))
		for i := range key {
			key[i] = 0
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	_, err = opsManager().ConfigureMemory(ctx, d, cfg, provider.SecretPath, nil)
	if err != nil {
		return err
	}
	fmt.Fprintln(m.Out, "Saved. Memory worker reloaded. Model not tested.")
	test, err := confirmModelTest(m)
	if err != nil || !test {
		return err
	}
	cfg.Secret = ""
	testCtx, stop := context.WithTimeout(context.Background(), 60*time.Second)
	defer stop()
	r, err := opsManager().TestMemory(testCtx, d, cfg, nil)
	return reportModelTest(m.Out, "responses", r.HTTPStatus, err)
}

func menuProviderDeployment(ctx context.Context, root string) (ops.Deployment, ops.ProviderConfig, error) {
	empty := ""
	return providerDeployment(ctx, providerFlags{root: &root, base: &empty, model: &empty, secret: &empty})
}

func menuWorker(m ConfigureMenuIO) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	d, cfg, err := menuProviderDeployment(ctx, m.Root)
	if err != nil {
		return err
	}
	fmt.Fprintln(m.Out, "Worker model configuration (Enter keeps current value)")
	for {
		cfg.BaseURL, err = menuValue(m, "Base URL", cfg.BaseURL)
		if err != nil {
			return err
		}
		if err = ops.ValidateModelBaseURL(cfg.BaseURL); err != nil {
			fmt.Fprintf(m.ErrOut, "%s Nothing was saved.\n", err)
			continue
		}
		break
	}
	provider, currentModel, qualified := strings.Cut(cfg.Model, "/")
	if !qualified {
		provider, currentModel = "cliproxyapi", cfg.Model
	}
	fmt.Fprintf(m.Out, "Model [%s]: ", safeLabel(currentModel))
	model, err := inputLine(sharedInput(m.In))
	if err != nil {
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(m.Out, "Cancelled. Nothing was saved.")
		}
		return err
	}
	if model != "" {
		if !strings.Contains(model, "/") {
			model = provider + "/" + model
		}
		cfg.Model = model
	}
	for {
		cfg.ReasoningEffort, err = menuValue(m, "Reasoning effort (none/low/medium/high/max; empty keeps default)", cfg.ReasoningEffort)
		if err != nil {
			return err
		}
		if err := ops.ValidateReasoningEffort(cfg.ReasoningEffort); err != nil {
			fmt.Fprintf(m.ErrOut, "%s Nothing was saved.\n", err)
			continue
		}
		break
	}
	if cfg.SecretPath, err = menuValue(m, "Key file (Enter uses current)", cfg.SecretPath); err != nil {
		return err
	}
	fmt.Fprint(m.Out, "API key (leave empty to keep current): ")
	secret, err := m.PromptSecret(m.Out)
	if err != nil {
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(m.Out, "Cancelled. Nothing was saved.")
		}
		return err
	}
	if len(secret) == 0 {
		if err := ops.ValidateKeyFile(cfg.SecretPath); err != nil {
			return err
		}
		secret, err = os.ReadFile(cfg.SecretPath)
		if err != nil {
			return errors.New("key file is unavailable")
		}
	}
	cfg.Secret = strings.TrimSpace(string(secret))
	for i := range secret {
		secret[i] = 0
	}
	if _, err := opsManager().ConfigureProvider(ctx, d, cfg, nil); err != nil {
		return err
	}
	fmt.Fprintln(m.Out, "Saved. Worker reloaded. Model not tested.")
	test, err := confirmModelTest(m)
	if err != nil || !test {
		return err
	}
	cfg.Secret = ""
	testCtx, stop := context.WithTimeout(context.Background(), 60*time.Second)
	defer stop()
	r, err := opsManager().TestProvider(testCtx, d, cfg, nil)
	return reportModelTest(m.Out, "chat (streaming)", r.HTTPStatus, err)
}

func menuTestWorker(root string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	d, cfg, err := menuProviderDeployment(ctx, root)
	if err != nil {
		return err
	}
	r, err := opsManager().TestProvider(ctx, d, cfg, nil)
	return reportModelTest(out, "chat (streaming)", r.HTTPStatus, err)
}

func menuTestModel(m ConfigureMenuIO, kind string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := ops.DiscoverDeployment(ctx, opsManager(), m.Root)
	if err != nil {
		return err
	}
	c, err := d.MenuModelConfig(kind)
	if err != nil {
		return err
	}
	return runMenuModelTest(m, c, kind)
}

func confirmModelTest(m ConfigureMenuIO) (bool, error) {
	in := sharedInput(m.In)
	for {
		fmt.Fprint(m.Out, "Send one model test request now? [y/n]: ")
		answer, err := inputLine(in)
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(m.Out, "No test request sent (input closed).")
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("no test request sent: could not read confirmation: %w", err)
		}
		switch strings.ToLower(answer) {
		case "y", "yes":
			return true, nil
		case "n", "no":
			fmt.Fprintln(m.Out, "No test request sent.")
			return false, nil
		default:
			fmt.Fprintln(m.Out, "Enter y to test or n to skip.")
		}
	}
}

func runMenuModelTest(m ConfigureMenuIO, c ops.ModelConfig, kind string) error {
	if _, err := c.Normalized(); err != nil {
		return fmt.Errorf("%s: %w", kind, err)
	}
	style := c.APIStyle
	if style == "" {
		var err error
		fmt.Fprint(m.Out, "Protocol to test (responses/chat) [responses]: ")
		style, err = inputLine(sharedInput(m.In))
		if err != nil {
			return err
		}
		style = strings.TrimSpace(style)
	}
	return sendMenuModelTest(m.Out, c, kind, style)
}

func sendMenuModelTest(out io.Writer, c ops.ModelConfig, kind, style string) error {
	r, err := ops.TestMenuModel(context.Background(), c, kind, nil, style)
	return reportModelTest(out, r.Style, r.HTTPStatus, err)
}

func reportModelTest(out io.Writer, style string, status int, err error) error {
	if err != nil {
		if style != "" {
			return fmt.Errorf("%s: %w", style, err)
		}
		return err
	}
	fmt.Fprintf(out, "PASS protocol=%s HTTP %d (generation only)\n", safeLabel(style), status)
	return nil
}
