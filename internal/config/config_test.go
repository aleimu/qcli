package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoad_MissingFile_ReturnsEmpty — config.Load must not return an
// error when the file does not exist; the caller falls back to env.
func TestLoad_MissingFile_ReturnsEmpty(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "no-such.yaml")
	cfg, err := Load(missing, nil)
	if err != nil {
		t.Fatalf("expected nil err for missing file, got %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil cfg")
	}
	if cfg.Provider != "" {
		t.Errorf("expected empty provider, got %q", cfg.Provider)
	}
}

// TestLoad_YAMLOverridesDefaults — when a default is passed in, any
// value present in YAML must override it.
func TestLoad_YAMLOverridesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(path, []byte("provider: openai\nlog_level: debug\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defaults := &Config{Provider: "mock", LogLevel: "info"}
	cfg, err := Load(path, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "openai" {
		t.Errorf("expected provider=openai, got %q", cfg.Provider)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("expected log_level=debug, got %q", cfg.LogLevel)
	}
}

// TestEnvOverride_AnthropicBaseURL — PR0: ANTHROPIC_BASE_URL must be
// picked up by envOverrides and copied into both Anthropic.BaseURL
// (provider-specific) and the top-level BaseURL (used as the default
// for adapter wiring).
func TestEnvOverride_AnthropicBaseURL(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "https://proxy.example/v1")
	cfg := &Config{}
	envOverrides(cfg)
	if cfg.Anthropic.BaseURL != "https://proxy.example/v1" {
		t.Errorf("Anthropic.BaseURL not set, got %q", cfg.Anthropic.BaseURL)
	}
	if cfg.BaseURL != "https://proxy.example/v1" {
		t.Errorf("top-level BaseURL not synced, got %q", cfg.BaseURL)
	}
}

// TestEnvOverride_OPENAI_BASE_URL — existing behaviour, regression
// guard for PR0 changes.
func TestEnvOverride_OPENAI_BASE_URL(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "https://api.openai.com/v1")
	cfg := &Config{}
	envOverrides(cfg)
	if cfg.OpenAI.BaseURL != "https://api.openai.com/v1" {
		t.Errorf("OpenAI.BaseURL not set, got %q", cfg.OpenAI.BaseURL)
	}
}

// TestApplyFlags_OnlySetWins — CLI flags use "" / false as their
// default, so a non-empty flag value indicates "user explicitly set
// this". ApplyFlags must only override config in that case.
func TestApplyFlags_OnlySetWins(t *testing.T) {
	cfg := &Config{Provider: "openai", Model: "gpt-4o"}
	empty := ""
	debug := false
	debugTrue := true

	// Empty flag: must not clobber existing config.
	cfg.ApplyFlags(&empty, &empty, &empty, &empty, &empty, &debug)
	if cfg.Provider != "openai" || cfg.Model != "gpt-4o" {
		t.Errorf("empty flags overwrote config: %+v", cfg)
	}

	// Non-empty flag: must win.
	model := "gpt-4o-mini"
	cfg.ApplyFlags(&empty, &model, &empty, &empty, &empty, &debugTrue)
	if cfg.Model != "gpt-4o-mini" {
		t.Errorf("expected model overridden to gpt-4o-mini, got %q", cfg.Model)
	}
	if !cfg.Debug {
		t.Error("expected debug=true to override")
	}
}
