package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/config"
	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/logging"
	"github.com/example/qcli/internal/skill"
	"github.com/example/qcli/internal/skill/file"
	"github.com/example/qcli/internal/skill/policy"
	"github.com/example/qcli/internal/skill/shell"
	"github.com/example/qcli/internal/ui"
)

func main() {
	// Define all flags with empty-string/zero defaults (actual defaults come from config.yaml)
	provider := flag.String("provider", "", "LLM provider: openai, anthropic, mock (default: from config.yaml)")
	model := flag.String("model", "", "model name (default: from config.yaml)")
	baseURL := flag.String("base-url", "", "API base URL for OpenAI-compatible endpoints (default: from config.yaml)")
	apiKey := flag.String("api-key", "", "API key (default: from config.yaml or OPENAI_API_KEY env)")
	debug := flag.Bool("debug", false, "enable debug logging")
	logFile := flag.String("log-file", "", "path to log file (default: from config.yaml, or app.log if not set)")
	configPath := flag.String("config", "config.yaml", "path to config.yaml")

	// Non-interactive mode: -chat "<message>" runs a single turn and
	// exits, skipping the TUI. Streaming is controlled by -streaming
	// (overrides config.yaml llm.streaming) and chunks are written
	// to stdout incrementally so the user sees text live.
	chatMessage := flag.String("chat", "", `non-interactive single message; -chat "<msg>" runs one turn and exits (skips TUI)`)
	streamingOverride := flag.Bool("streaming", false, "in -chat mode, force-enable Plan C streaming (overrides llm.streaming in config)")

	flag.Parse()

	// Load config.yaml with defaults, then apply env var overrides
	// CLI flags will be applied via cfg.ApplyFlags() after this
	cfg, err := config.Load(*configPath, nil)
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "warning: failed to load config.yaml: %v\n", err)
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	// Apply CLI flags (highest priority) on top of env/config.yaml values
	cfg.ApplyFlags(provider, model, baseURL, apiKey, logFile, debug)

	// Resolve effective values with sensible defaults
	effectiveProvider := cfg.Provider
	if effectiveProvider == "" {
		effectiveProvider = "mock"
	}
	effectiveModel := cfg.Model
	effectiveBaseURL := cfg.BaseURL
	effectiveAPIKey := cfg.APIKey

	// Create logger — DEBUG if cfg.Debug or -debug flag is set
	logger := logging.New(logging.INFO)
	// Also check log_level string for debug
	if cfg.Debug || strings.ToLower(cfg.LogLevel) == "debug" {
		logger.SetLevel(logging.DEBUG)
	}
	if cfg.LogFile != "" {
		if err := logger.InitFileLog(cfg.LogFile, cfg.LogAppend); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to open log file %q: %v\n", cfg.LogFile, err)
		} else {
			mode := "append"
			if !cfg.LogAppend {
				mode = "overwrite"
			}
			logger.InfoStdout("MAIN", fmt.Sprintf("logging to file: %s (%s mode) debug=%v", cfg.LogFile, mode, cfg.Debug))
		}
	}
	if cfg.Debug {
		logger.Debug("MAIN", fmt.Sprintf("provider=%s model=%s baseURL=%s", effectiveProvider, effectiveModel, effectiveBaseURL))
	}

	// Create LLM adapter
	var adapter llm.Adapter
	switch effectiveProvider {
	case "openai":
		// Resolve effective values for OpenAI
		apiKeyToUse := effectiveAPIKey
		if apiKeyToUse == "" {
			apiKeyToUse = cfg.OpenAI.APIKey
		}
		if apiKeyToUse == "" {
			apiKeyToUse = os.Getenv("OPENAI_API_KEY")
		}
		if apiKeyToUse == "" {
			fmt.Fprintln(os.Stderr, "error: OPENAI_API_KEY not set (via flag, config, or env)")
			os.Exit(1)
		}

		modelToUse := effectiveModel
		if modelToUse == "" {
			modelToUse = cfg.OpenAI.Model
		}
		if modelToUse == "" {
			modelToUse = "gpt-4o"
		}

		baseURLToUse := effectiveBaseURL
		if baseURLToUse == "" {
			baseURLToUse = cfg.OpenAI.BaseURL
		}
		if baseURLToUse == "" {
			baseURLToUse = "https://api.openai.com"
		}

		if cfg.Debug {
			logger.Debug("MAIN", fmt.Sprintf("creating OpenAI adapter: model=%q baseURL=%q", modelToUse, baseURLToUse))
		}
		adapter = llm.NewOpenAIAdapter(apiKeyToUse, modelToUse, baseURLToUse, logger)

	case "anthropic":
		// PR0-safety: Anthropic Messages API uses a different wire format
		// from OpenAI, and we have not implemented it yet. Previously
		// this case silently fell back to a mock adapter, which made it
		// possible to "configure" Anthropic and get fake responses with
		// no warning. Reject explicitly instead.
		apiKeyToUse := effectiveAPIKey
		if apiKeyToUse == "" {
			apiKeyToUse = cfg.Anthropic.APIKey
		}
		if apiKeyToUse == "" {
			apiKeyToUse = os.Getenv("ANTHROPIC_API_KEY")
		}
		if apiKeyToUse == "" {
			fmt.Fprintln(os.Stderr, "error: ANTHROPIC_API_KEY not set")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "error: provider=anthropic is not implemented in this build.")
		fmt.Fprintln(os.Stderr, "       The Anthropic Messages API has a different wire format")
		fmt.Fprintln(os.Stderr, "       from OpenAI-compatible providers and requires a dedicated")
		fmt.Fprintln(os.Stderr, "       adapter (see doc/PLAN.md, future work).")
		fmt.Fprintln(os.Stderr, "       Workaround: use an OpenAI-compatible proxy (e.g. Anthropic")
		fmt.Fprintln(os.Stderr, "       on OpenRouter) with provider=openai + base_url=<proxy>.")
		os.Exit(2)

	case "mock":
		modelToUse := effectiveModel
		if modelToUse == "" {
			modelToUse = "mock-llm"
		}
		adapter = llm.NewMockAdapter(modelToUse, logger)

	default:
		fmt.Fprintf(os.Stderr, "error: unknown provider %q\n", effectiveProvider)
		os.Exit(1)
	}

	// Register skills
	shellSkill := shell.New()
	fileSkill := file.New()
	skill.Register(shellSkill)
	skill.Register(fileSkill)

	// Install the path policy. When the user did not configure a
	// sandbox: block, the policy package's built-in default denylist
	// applies. An empty DenyWrite list in config disables the sandbox.
	sandboxConfigured := cfg.Sandbox.BaseDir != "" ||
		cfg.Sandbox.DenyWrite != nil ||
		cfg.Sandbox.AllowWrite != nil
	pol := &policy.PathPolicy{
		BaseDir:         cfg.Sandbox.BaseDir,
		DenyWriteGlobs:  cfg.Sandbox.DenyWrite,
		AllowWriteGlobs: cfg.Sandbox.AllowWrite,
	}
	if !sandboxConfigured {
		// Replace with defaultPolicy: built-in denylist, no overrides.
		pol = &policy.PathPolicy{
			BaseDir:        cfg.Sandbox.BaseDir,
			DenyWriteGlobs: append([]string(nil), policy.DefaultDenyWrite...),
		}
	}
	policy.SetGlobal(pol)

	// Create agent loop
	loop := agent.NewLoop(adapter, logger)
	// Plan C: opt into hybrid streaming if the user enabled it in config.
	loop.SetStreaming(cfg.LLM.Streaming)
	if cfg.LLM.Streaming {
		logger.InfoStdout("MAIN", "streaming mode: enabled (Plan C — first LLM call streams; continuations non-stream)")
	}

	// Branch: non-interactive (-chat) mode bypasses the TUI and runs
	// a single turn end-to-end, streaming chunks directly to stdout.
	// Interactive mode starts the Bubble Tea TUI as before.
	ctx := context.Background()
	if *chatMessage != "" {
		runChatMode(ctx, loop, logger, *chatMessage, *streamingOverride)
		return
	}

	// Start TUI
	tui := ui.New(logger, loop)
	tui.Run(ctx)
}

// runChatMode executes a single agent turn non-interactively, writing
// the LLM's text and tool events to stdout. If streamOverride is true,
// Plan C streaming is forced on (regardless of config). The function
// exits the process on completion — it does not return to main().
func runChatMode(ctx context.Context, loop *agent.Loop, logger *logging.Logger, msg string, streamOverride bool) {
	if streamOverride {
		loop.SetStreaming(true)
		logger.InfoStdout("MAIN", "streaming mode: forced on by -streaming flag")
	}

	// Use a small bufio.Writer around stdout and flush after every
	// chunk so the user sees text appear in real time even when stdout
	// is a pipe or a file (both of which are block-buffered at the OS
	// level by default).
	out := bufio.NewWriterSize(os.Stdout, 4096)
	defer out.Flush()

	hooks := agent.Hooks{
		OnTextChunk: func(text string) {
			out.WriteString(text)
			if err := out.Flush(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: stdout flush failed: %v\n", err)
			}
		},
		OnToolCall: func(name, args, result string) {
			fmt.Fprintf(out, "\n[tool: %s]\n", name)
			if len(args) > 200 {
				args = args[:200] + "..."
			}
			fmt.Fprintf(out, "[args: %s]\n", args)
			if len(result) > 200 {
				result = result[:200] + "..."
			}
			fmt.Fprintf(out, "[result: %s]\n", result)
			if err := out.Flush(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: stdout flush failed: %v\n", err)
			}
		},
	}

	if logger != nil {
		logger.Debug("MAIN", fmt.Sprintf("-chat: %q (streaming=%v)", truncateForLog(msg, 120), streamOverride || loop.IsStreaming()))
	}

	resp, err := loop.RunOnce(ctx, msg, hooks)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	// Trailing newline so the shell prompt doesn't glue to the last
	// word of the response.
	out.WriteString("\n")
	out.Flush()
	_ = resp // hooks already wrote the content; resp kept for log/debug.
}

func truncateForLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
