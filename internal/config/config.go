package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Config holds all configuration values.
// Priority (highest to lowest): CLI flag > env var > config.yaml > hardcoded default.
type Config struct {
	// App-level settings
	Provider   string `yaml:"provider"`    // LLM provider: openai, anthropic, mock
	Model     string `yaml:"model"`       // model name (provider-specific)
	BaseURL   string `yaml:"base_url"`    // API base URL for OpenAI-compatible endpoints
	APIKey    string `yaml:"api_key"`     // API key (provider-specific)
	Debug     bool   `yaml:"debug"`      // enable debug logging
	LogFile   string `yaml:"log_file"`   // path to log file (empty = no file logging)
	LogLevel  string `yaml:"log_level"`   // log level: DEBUG, INFO, RESULT
	LogAppend bool   `yaml:"log_append"`  // append to log file (true=append, false=overwrite); default true

	// Provider-specific blocks (used as fallback when top-level is empty)
	OpenAI    OpenAIConfig    `yaml:"openai"`
	Anthropic AnthropicConfig `yaml:"anthropic"`

	// Sandbox governs file/shell skill write permissions.
	Sandbox SandboxConfig `yaml:"sandbox"`

	// LLM governs LLM call behavior.
	LLM LLMConfig `yaml:"llm"`

	// Prompts governs where qcli's prompt fragments are loaded from.
	// See internal/prompt for the lookup order and the bundle of
	// files (system.md, style.md, workflow.md).
	Prompts PromptsConfig `yaml:"prompts"`

	// Memory governs the persistent fact store. See internal/memory
	// and the memory skill for the storage layout (JSONL, two-tier
	// user + project, project overrides user on key collision).
	// If Memory is the zero value, defaults are applied at startup
	// (UserPath=~/.qcli/memory.jsonl, ProjectPath=.qcli/memory.jsonl,
	// AutoLoad=true, AutoSave=true).
	Memory MemoryConfig `yaml:"memory"`

	// Subagents governs the `task` skill's delegation profiles.
	// The user-facing LLM picks a preset by name (e.g.
	// "researcher" or "coder") and the subagent package runs a
	// fresh loop with the preset's system prompt and resource
	// caps. Two presets ship built-in (researcher, coder); users
	// can add more in config.yaml — they all share the same
	// SubagentPreset shape. If Subagents is the zero value, the
	// task skill registers with built-in defaults.
	Subagents SubagentsConfig `yaml:"subagents"`

	// Context governs the context-window manager (v1.0-rc).
	// Fields map 1:1 to qcontext.Policy: max_tokens,
	// compact_threshold, keep_recent_messages,
	// tool_result_keep_chars. Zero values are filled in
	// from qcontext.DefaultPolicy at startup.
	Context ContextConfig `yaml:"context"`
}

// ContextConfig is the YAML shape of the optional
// `context:` block. See doc/CONTEXT_MEMORY_PLAN.md §6.
type ContextConfig struct {
	// MaxTokens is the model's effective context window in
	// tokens. Default 30000.
	MaxTokens int `yaml:"max_tokens"`

	// CompactThreshold (0..1) is the fraction of MaxTokens
	// at which auto-compaction kicks in. Default 0.75.
	CompactThreshold float64 `yaml:"compact_threshold"`

	// KeepRecentMessages is the number of most-recent
	// messages that are NEVER compacted. Default 6.
	KeepRecentMessages int `yaml:"keep_recent_messages"`

	// ToolResultKeepChars caps a single tool result's
	// length. Results longer than 2*keep are head+tail
	// truncated. Default 500. Set to 0 to disable.
	ToolResultKeepChars int `yaml:"tool_result_keep_chars"`
}

// SubagentsConfig is the YAML shape of the optional `subagents:`
// block. The Presets map is keyed by the name the LLM will use
// when calling the task skill (e.g. {"agent": "researcher"}).
//
// Unknown preset names passed by the LLM are rejected with a
// clear error rather than silently falling back to a default —
// silent fallback would mask a typo and waste a turn.
type SubagentsConfig struct {
	// Presets is keyed by preset name (lowercase, snake_case).
	// Common keys: "researcher", "coder". Users can add their own.
	Presets map[string]SubagentPreset `yaml:"presets"`
}

// SubagentPreset is the YAML shape of one entry under
// `subagents.presets.<name>`. All fields are optional; defaults
// are applied in subagent.Spawn if a field is the zero value.
type SubagentPreset struct {
	// SystemPrompt is sent as the first message of the
	// sub-agent's loop. The user typically encodes the
	// sub-agent's role and tool-use policy here.
	SystemPrompt string `yaml:"system_prompt"`

	// MaxTurns caps how many LLM↔tool cycles the sub-agent
	// can run before being torn down. Default 5.
	MaxTurns int `yaml:"max_turns"`

	// MaxTokens caps the estimated token budget for the
	// sub-agent's accumulated context. The subagent package
	// does not yet enforce a hard cap (PR3 will); this is
	// for documentation and future use. Default 20000.
	MaxTokens int `yaml:"max_tokens"`
}

// MemoryConfig is the YAML shape of the optional `memory:` block.
//
// All fields are optional. The user-level path is resolved against
// the user's home directory (~ expansion); the project-level path
// is resolved against the process cwd at startup.
type MemoryConfig struct {
	// UserPath is the user-level long-term file. Tilde (~) expands
	// to $HOME / %USERPROFILE%. Empty means use the default
	// "~/.qcli/memory.jsonl".
	UserPath string `yaml:"user_path"`

	// ProjectPath is the project-level long-term file. Relative
	// paths resolve against the cwd at startup. Empty means use
	// the default ".qcli/memory.jsonl".
	ProjectPath string `yaml:"project_path"`

	// AutoLoad, if true (default), reads the JSONL files into
	// memory at startup. If false, the memory store starts empty
	// each session (working memory is unaffected).
	AutoLoad bool `yaml:"auto_load"`

	// AutoSave, if true (default), rewrites the JSONL files at
	// graceful shutdown. If false, the working state is lost
	// on exit. This is risky and mainly useful for tests.
	AutoSave bool `yaml:"auto_save"`
}

// PromptsConfig is the YAML shape of the optional `prompts:` block.
//
// All fields are optional. If Prompts.Dir is empty, the loader uses
// the built-in default fragments embedded in the binary (qcli's
// v0.5-style terse behavior). If Prompts.Dir points at a directory,
// any .md file present there overrides the default for that fragment;
// missing files fall back to the embedded default.
type PromptsConfig struct {
	// Dir is the directory containing the prompt fragment files
	// (system.md, style.md, workflow.md). Empty means "use
	// embedded defaults only" — the v0.5 behavior.
	Dir string `yaml:"dir"`
}

// LLMConfig is the YAML shape of the optional `llm:` block.
type LLMConfig struct {
	// Streaming controls Plan C (hybrid streaming). When true, the first
	// LLM call per turn uses SSE so the user sees text live; continuation
	// calls (after a tool result) still use NonStreaming. When false, all
	// calls go NonStreaming (the v0.5 default).
	Streaming bool `yaml:"streaming"`
}

// SandboxConfig is the YAML shape of the optional `sandbox:` block.
//
// All fields are optional. If Sandbox is the zero value, the policy
// package applies its built-in default denylist (sensitive system paths).
// Set DenyWrite to an empty slice to disable the sandbox entirely.
type SandboxConfig struct {
	// BaseDir, if non-empty, is the directory the shell skill is locked
	// to. File skill paths are also resolved against this. Empty means
	// "use the process working directory".
	BaseDir string `yaml:"base_dir"`

	// DenyWrite is a list of glob patterns. The model may not write to
	// any path matching these. Supports ** for any-depth matching and
	// ~ for the user's home directory.
	DenyWrite []string `yaml:"deny_write"`

	// AllowWrite is a list of glob patterns. Any path matching one of
	// these overrides DenyWrite. Use this to punch a hole in a
	// sensitive directory.
	AllowWrite []string `yaml:"allow_write"`
}

type OpenAIConfig struct {
	APIKey  string `yaml:"api_key"`
	Model   string `yaml:"model"`
	BaseURL string `yaml:"base_url"`
}

type AnthropicConfig struct {
	APIKey  string `yaml:"api_key"`
	Model   string `yaml:"model"`
	BaseURL string `yaml:"base_url"` // for Anthropic-compatible proxies (OpenRouter etc.)
}

// Load reads config.yaml from the given path and merges all sources.
// Priority (highest to lowest): CLI flag > env var > config.yaml.
// Pass pointers to already-parsed flag values; if a flag is set (non-default) it wins.
// For flags that are at their default value, env vars are checked next,
// then the config file, then the defaultValue as fallback.
func Load(path string, defaults *Config) (*Config, error) {
	cfg := &Config{}
	if defaults != nil {
		*cfg = *defaults
	}

	// 1. Try to load config.yaml
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		if err := yaml.NewDecoder(f).Decode(cfg); err != nil {
			return nil, fmt.Errorf("parse config.yaml: %w", err)
		}
	}

	// 2. Env var overrides (applied on top of config.yaml)
	envOverrides(cfg)

	// 3. Return; CLI flag overrides are applied by the caller via ApplyFlags
	return cfg, nil
}

// ApplyFlags applies CLI flag values on top of the config.
// Call this after flag.Parse() with the loaded config and flag pointers.
// A flag value is "set" if it differs from its default; set flags always win.
func (c *Config) ApplyFlags(provider, model, baseURL, apiKey, logFile *string, debug *bool) {
	if *provider != "" {
		c.Provider = *provider
	}
	if *model != "" {
		c.Model = *model
	}
	if *baseURL != "" {
		c.BaseURL = *baseURL
	}
	if *apiKey != "" {
		c.APIKey = *apiKey
	}
	if *debug {
		c.Debug = true
	}
	if *logFile != "" {
		c.LogFile = *logFile
	}
}

func envOverrides(cfg *Config) {
	if v := os.Getenv("PROVIDER"); v != "" {
		cfg.Provider = v
	}
	if v := os.Getenv("MODEL"); v != "" {
		cfg.Model = v
	}
	if v := os.Getenv("BASE_URL"); v != "" {
		cfg.BaseURL = v
	}
	if v := os.Getenv("DEBUG"); v != "" {
		cfg.Debug = v == "true" || v == "1"
	}
	if v := os.Getenv("LOG_FILE"); v != "" {
		cfg.LogFile = v
	}

	// OpenAI
	if v := os.Getenv("OPENAI_API_KEY"); v != "" {
		cfg.OpenAI.APIKey = v
		cfg.APIKey = v
	}
	if v := os.Getenv("OPENAI_MODEL"); v != "" {
		cfg.OpenAI.Model = v
		cfg.Model = v
	}
	if v := os.Getenv("OPENAI_BASE_URL"); v != "" {
		cfg.OpenAI.BaseURL = v
		cfg.BaseURL = v
	}

	// Anthropic
	if v := os.Getenv("ANTHROPIC_API_KEY"); v != "" {
		cfg.Anthropic.APIKey = v
		cfg.APIKey = v
	}
	if v := os.Getenv("ANTHROPIC_MODEL"); v != "" {
		cfg.Anthropic.Model = v
		cfg.Model = v
	}
	if v := os.Getenv("ANTHROPIC_BASE_URL"); v != "" {
		cfg.Anthropic.BaseURL = v
		cfg.BaseURL = v
	}
}
