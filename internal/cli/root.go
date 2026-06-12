// Package cli assembles qcli's binary entry point from small, focused
// helpers. The old cmd/qcli/main.go was a 268-line god-function; PR2 of
// doc/PLAN.md splits it so each piece (flag parsing, logger setup,
// adapter construction, sandbox install, chat-mode orchestration) is a
// self-contained function that can be reasoned about — and tested — in
// isolation.
//
// The only exported entry point is Run(args []string) int. It returns
// the process exit code so cmd/qcli/main.go can pass it straight to
// os.Exit without leaking this package's internals.
package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/agent/subagent"
	qcontext "github.com/example/qcli/internal/context"
	"github.com/example/qcli/internal/config"
	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/logging"
	memorypkg "github.com/example/qcli/internal/memory"
	"github.com/example/qcli/internal/prompt"
	"github.com/example/qcli/internal/skill"
	"github.com/example/qcli/internal/skill/compact"
	"github.com/example/qcli/internal/skill/file"
	memskill "github.com/example/qcli/internal/skill/memory"
	"github.com/example/qcli/internal/skill/policy"
	"github.com/example/qcli/internal/skill/shell"
	taskskill "github.com/example/qcli/internal/skill/task"
	"github.com/example/qcli/internal/ui"
)

// flagValues holds the parsed CLI flags. Keeping these in a struct (vs.
// a bunch of bare *string/*bool in main) makes the helpers easier to
// pass around and easier to test with synthetic flag sets.
//
// The fields are pointers because Config.ApplyFlags takes *string/*bool;
// storing *string directly (the natural FlagSet output) avoids an extra
// dereference at every call site.
type flagValues struct {
	provider          *string
	model             *string
	baseURL           *string
	apiKey            *string
	debug             *bool
	logFile           *string
	configPath        *string
	chatMessage       *string
	streamingOverride *bool
}

// parseFlags builds a fresh FlagSet from args, applies it, and returns
// the parsed values. Using a private FlagSet (not the package-global
// flag.CommandLine) means tests can call parseFlags with synthetic
// argument lists without polluting the global state.
func parseFlags(args []string) (*flagValues, error) {
	fs := flag.NewFlagSet("qcli", flag.ContinueOnError)

	fv := &flagValues{}
	fv.provider = fs.String("provider", "", "LLM provider: openai, anthropic, mock (default: from config.yaml)")
	fv.model = fs.String("model", "", "model name (default: from config.yaml)")
	fv.baseURL = fs.String("base-url", "", "API base URL for OpenAI-compatible endpoints (default: from config.yaml)")
	fv.apiKey = fs.String("api-key", "", "API key (default: from config.yaml or OPENAI_API_KEY env)")
	fv.debug = fs.Bool("debug", false, "enable debug logging")
	fv.logFile = fs.String("log-file", "", "path to log file (default: from config.yaml, or app.log if not set)")
	fv.configPath = fs.String("config", "config.yaml", "path to config.yaml")
	fv.chatMessage = fs.String("chat", "", `non-interactive single message; -chat "<msg>" runs one turn and exits (skips TUI)`)
	fv.streamingOverride = fs.Bool("streaming", false, "in -chat mode, force-enable Plan C streaming (overrides llm.streaming in config)")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return fv, nil
}

// setupLogger creates a logger at INFO level and, if debug is enabled
// either via flag or config, promotes it to DEBUG. Also opens the log
// file (if configured) and prints a startup banner.
func setupLogger(cfg *config.Config) *logging.Logger {
	logger := logging.New(logging.INFO)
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
	return logger
}

// buildAdapter resolves the LLM provider and constructs the matching
// Adapter. The provider switch handles a few error cases explicitly:
//   - openai with no API key anywhere (flag / config / env): exit 1
//   - anthropic: not yet implemented; exit 2 with a clear message
//   - mock: no credentials needed
//   - anything else: exit 1
//
// The returned exit code is the process exit code the caller should
// use (0 is not returned here — successful construction just returns
// (adapter, "", 0)).
func buildAdapter(cfg *config.Config, logger *logging.Logger) (llm.Adapter, string, int) {
	switch cfg.Provider {
	case "openai":
		apiKey := cfg.APIKey
		if apiKey == "" {
			apiKey = cfg.OpenAI.APIKey
		}
		if apiKey == "" {
			apiKey = os.Getenv("OPENAI_API_KEY")
		}
		if apiKey == "" {
			return nil, "error: OPENAI_API_KEY not set (via flag, config, or env)", 1
		}
		model := cfg.Model
		if model == "" {
			model = cfg.OpenAI.Model
		}
		if model == "" {
			model = "gpt-4o"
		}
		baseURL := cfg.BaseURL
		if baseURL == "" {
			baseURL = cfg.OpenAI.BaseURL
		}
		if baseURL == "" {
			baseURL = "https://api.openai.com"
		}
		if cfg.Debug {
			logger.Debug("MAIN", fmt.Sprintf("creating OpenAI adapter: model=%q baseURL=%q", model, baseURL))
		}
		return llm.NewOpenAIAdapter(apiKey, model, baseURL, logger), "", 0

	case "anthropic":
		// PR0-safety: Anthropic Messages API uses a different wire
		// format from OpenAI and we have not implemented it. Reject
		// explicitly so the user is not silently served a mock.
		return nil, "error: provider=anthropic is not implemented in this build.\n" +
			"       The Anthropic Messages API has a different wire format\n" +
			"       from OpenAI-compatible providers and requires a dedicated\n" +
			"       adapter (see doc/PLAN.md, future work).\n" +
			"       Workaround: use an OpenAI-compatible proxy (e.g. Anthropic\n" +
			"       on OpenRouter) with provider=openai + base_url=<proxy>.",
			2

	case "mock":
		model := cfg.Model
		if model == "" {
			model = "mock-llm"
		}
		return llm.NewMockAdapter(model, logger), "", 0

	default:
		return nil, fmt.Sprintf("error: unknown provider %q", cfg.Provider), 1
	}
}

// installSandbox wires the path policy based on config. If the user
// set any sandbox: field, use their values verbatim. Otherwise fall
// back to the built-in default denylist (SSH keys, AWS creds, system
// dirs) so the file/shell skills never get a free pass.
func installSandbox(cfg *config.Config) {
	sandboxConfigured := cfg.Sandbox.BaseDir != "" ||
		cfg.Sandbox.DenyWrite != nil ||
		cfg.Sandbox.AllowWrite != nil
	pol := &policy.PathPolicy{
		BaseDir:         cfg.Sandbox.BaseDir,
		DenyWriteGlobs:  cfg.Sandbox.DenyWrite,
		AllowWriteGlobs: cfg.Sandbox.AllowWrite,
	}
	if !sandboxConfigured {
		pol = &policy.PathPolicy{
			BaseDir:        cfg.Sandbox.BaseDir,
			DenyWriteGlobs: append([]string(nil), policy.DefaultDenyWrite...),
		}
	}
	policy.SetGlobal(pol)
}

// installContextManager builds the qcontext.Manager from
// config. Zero fields in cfg.Context are replaced with
// qcontext.DefaultPolicy values. Also returns the
// summarizer the manager will use; both are nil when
// the manager is disabled (MaxTokens == 0 is the explicit
// "off" signal — see below).
//
// Returning nil for either is a legitimate "context
// management is off" path: cli/root.go skips the compact
// skill registration and does not call SetContextManager
// on the loop, so buildMessages uses the raw history
// (v1.0-beta behavior).
func installContextManager(cfg *config.Config, adapter llm.Adapter, logger *logging.Logger) (*qcontext.Manager, qcontext.Summarizer) {
	// Build the policy from config, filling zero fields.
	p := qcontext.Policy{
		MaxTokens:           cfg.Context.MaxTokens,
		CompactThreshold:    cfg.Context.CompactThreshold,
		KeepRecentMessages:  cfg.Context.KeepRecentMessages,
		ToolResultKeepChars: cfg.Context.ToolResultKeepChars,
	}
	// If the user gave us a non-positive MaxTokens, they
	// want context management OFF. Skip the manager (and
	// the LLM-backed summarizer — no point in having one).
	if p.MaxTokens <= 0 {
		if logger != nil {
			logger.InfoStdout("MAIN", "context manager: disabled (context.max_tokens <= 0)")
		}
		return nil, nil
	}
	mgr := qcontext.NewManager(p)
	sum := qcontext.NewLLMSummarizer(adapter, logger)
	if logger != nil {
		logger.InfoStdout("MAIN", fmt.Sprintf("context manager: %s", mgr.FormatPolicy()))
	}
	return mgr, sum
}

// installSubagents builds the preset table for the task skill.
// If cfg.Subagents.Presets is empty, two built-in defaults
// (researcher, coder) are installed so the LLM has at least
// one preset to call. User-defined presets in config.yaml
// REPLACE the defaults wholesale — we do not merge — so a user
// who wants to keep the built-ins must include them in their
// YAML.
//
// The returned (presets, defaultName) pair is passed straight
// to taskskill.New. defaultName is "researcher" when the
// built-in defaults are installed; otherwise we pick the first
// preset alphabetically (deterministic, but the LLM should
// always specify "agent" explicitly anyway).
// (researcher, coder) are installed so the LLM has at least
// one preset to call. User-defined presets in config.yaml
// REPLACE the defaults wholesale — we do not merge — so a user
// who wants to keep the built-ins must include them in their
// YAML.
//
// The returned (presets, defaultName) pair is passed straight
// to taskskill.New. defaultName is "researcher" when the
// built-in defaults are installed; otherwise we pick the first
// preset alphabetically (deterministic, but the LLM should
// always specify "agent" explicitly anyway).
func installSubagents(cfg *config.Config, logger *logging.Logger) (taskskill.Presets, string) {
	if len(cfg.Subagents.Presets) > 0 {
		// User-defined presets win. Translate from
		// config.SubagentPreset to subagent.Config.
		out := make(taskskill.Presets, len(cfg.Subagents.Presets))
		for name, p := range cfg.Subagents.Presets {
			out[name] = subagent.Config{
				Name:         name,
				SystemPrompt: p.SystemPrompt,
				MaxTurns:     p.MaxTurns,
				MaxTokens:    p.MaxTokens,
			}
		}
		// Pick the first preset alphabetically as default.
		first := ""
		for k := range out {
			if first == "" || k < first {
				first = k
			}
		}
		if logger != nil {
			logger.InfoStdout("MAIN", fmt.Sprintf("subagent presets loaded from config: %d (default=%q)", len(out), first))
		}
		return out, first
	}
	// Built-in defaults. These cover the two delegation
	// patterns the LLM is most likely to need:
	//   - "researcher" — read-only, returns a summary
	//   - "coder"      — can edit files, returns a diff summary
	defaults := taskskill.Presets{
		"researcher": {
			Name: "researcher",
			SystemPrompt: "You are a research sub-agent. Your job is to answer a " +
				"specific question with minimal side effects. Use shell/file tools " +
				"to gather information, but do NOT modify any files. Return a " +
				"concise summary (1-3 paragraphs) with file paths and line numbers.",
			MaxTurns:  5,
			MaxTokens: 20000,
		},
		"coder": {
			Name: "coder",
			SystemPrompt: "You are a coding sub-agent. Complete a focused " +
				"implementation task. Use file/shell tools to read and edit. " +
				"After completion, return a summary of what changed and any " +
				"verification done (build/vet/test results).",
			MaxTurns:  8,
			MaxTokens: 30000,
		},
	}
	if logger != nil {
		logger.InfoStdout("MAIN", "subagent presets: using built-in defaults (researcher, coder) — set subagents.presets in config.yaml to override")
	}
	return defaults, "researcher"
}

// registerBuiltInSkills installs the built-in skills (shell, file,
// memory, task, compact). Tests may unregister these to inject fakes; main
// callers should never need to.
//
// The memory skill is registered LAST so that the registry
// contains shell and file when the system prompt is rendered
// (loadSystemPrompts calls skill.List() to build the {{SKILLS}}
// table — memory should appear in that table once it is
// registered). The skill itself does not depend on registry
// order, so this is just a presentational concern.
//
// The task skill is registered after memory so its description
// (which mentions delegation and isolated context) does not
// need to be re-rendered into the system prompt mid-stream.
// It needs an LLM adapter so sub-agents it spawns share the
// same backend as the parent.
//
// The compact skill is registered last. It needs the loop
// (so it can read/write history) and the context manager
// (so it can apply the policy). The summarizer is the SAME
// one the loop was given (so manual compact and auto-
// compact produce the same kind of summary).
func registerBuiltInSkills(memMgr *memorypkg.Manager, cfg *config.Config, adapter llm.Adapter, loop *agent.Loop, ctxMgr *qcontext.Manager, summarizer qcontext.Summarizer, logger *logging.Logger) {
	skill.Register(shell.New())
	skill.Register(file.New())
	if memMgr != nil {
		skill.Register(memskill.New(memMgr))
	}
	// Task skill needs the subagents.presets block. If absent,
	// built-in defaults (researcher, coder) are installed so the
	// LLM has something to call. See installSubagents.
	presets, defaultName := installSubagents(cfg, logger)
	skill.Register(taskskill.New(presets, defaultName, adapter))
	// Compact skill: registered last so its description
	// (which mentions pruning and summarizing) renders into
	// the system prompt AFTER the others.
	if loop != nil && ctxMgr != nil {
		skill.Register(compact.New(loop, ctxMgr, summarizer))
	}
}

// loadSystemPrompts reads the prompt fragment files from
// cfg.Prompts.Dir and substitutes environment variables. Each
// fragment becomes one llm.Message with role=system. Returns nil
// (and logs nothing) if the directory is empty — the agent loop
// will then fall back to its hardcoded BuildSystemPrompt.
//
// We also render the registered skill list into the {{SKILLS}}
// placeholder so the model sees the tools it can call, even
// though their JSON schemas are sent separately in the tools array.
func loadSystemPrompts(cfg *config.Config, logger *logging.Logger) []llm.Message {
	if cfg.Prompts.Dir == "" {
		// No prompts dir configured — keep v0.5 behavior: the
		// agent loop uses its hardcoded BuildSystemPrompt. No
		// log line; this is the default.
		return nil
	}
	cwd, _ := os.Getwd()
	home, _ := os.UserHomeDir()
	skills := skill.List()
	descs := make([]prompt.SkillDesc, 0, len(skills))
	for _, s := range skills {
		descs = append(descs, prompt.SkillDesc{Name: s.Name(), Description: s.Description()})
	}
	env := prompt.Env{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		CWD:      cwd,
		Home:     home,
		GoVer:    runtime.Version(),
		SkillsMD: prompt.SkillsToMarkdown(descs),
	}
	sys, err := prompt.NewLoader(cfg.Prompts.Dir).Load(env)
	if err != nil {
		// Surface but don't fail — the user gets the legacy
		// hardcoded prompt and a log line.
		if logger != nil {
			logger.InfoStdout("MAIN", fmt.Sprintf("prompt load failed (using built-in defaults): %v", err))
		}
		return nil
	}
	if logger != nil {
		for f, src := range sys.SourceByFragment {
			logger.Debug("MAIN", fmt.Sprintf("prompt %s from %s", f, src))
		}
	}
	out := make([]llm.Message, 0, len(sys.Messages))
	for _, m := range sys.Messages {
		out = append(out, llm.Message{Role: m.Role, Content: m.Content})
	}
	return out
}

// installMemory builds the memory Manager from config, loads the
// JSONL files (if AutoLoad), seeds the working memory, and wires
// the Manager into the loop. Returns the Manager (also stored on
// the loop) or nil if memory is disabled.
//
// The Manager is returned even when both long-term layers fail to
// load — the working layer is still useful, and we want the
// memory skill to be available regardless. The logger is told
// about non-fatal errors so the user can debug.
//
// On graceful shutdown, the caller should invoke
// memMgr.FlushAtShutdown() (typically via defer in Run).
func installMemory(cfg *config.Config, logger *logging.Logger) *memorypkg.Manager {
	// Resolve user path (default ~/.qcli/memory.jsonl).
	userPath := cfg.Memory.UserPath
	if userPath == "" {
		userPath = memorypkg.DefaultUserPath
	}
	userPath, err := memorypkg.ResolveUserPath(userPath)
	if err != nil {
		if logger != nil {
			logger.InfoStdout("MAIN", fmt.Sprintf("memory: cannot resolve user path: %v (continuing without user-level)", err))
		}
		userPath = ""
	}

	// Resolve project path (default .qcli/memory.jsonl).
	projectPath := cfg.Memory.ProjectPath
	if projectPath == "" {
		projectPath = memorypkg.DefaultProjectPath
	}
	cwd, _ := os.Getwd()
	projectPath, err = memorypkg.ResolveProjectPath(projectPath, cwd)
	if err != nil {
		if logger != nil {
			logger.InfoStdout("MAIN", fmt.Sprintf("memory: cannot resolve project path: %v (continuing without project-level)", err))
		}
		projectPath = ""
	}

	// Build the stores. They start empty; Load is opt-in.
	working := memorypkg.NewWorkingMemory()
	var userLT, projLT *memorypkg.LongTermMemory
	if userPath != "" {
		userLT = memorypkg.NewLongTermMemory(userPath)
	}
	if projectPath != "" {
		projLT = memorypkg.NewLongTermMemory(projectPath)
	}

	// Load. AutoLoad defaults to true (zero-value is false in
	// Go, so we apply the default explicitly).
	autoLoad := cfg.Memory.AutoLoad || !cfg.Memory.AutoLoad && userPath == "" && projectPath == ""
	// Above is over-clever; simplify:
	autoLoad = true
	if !cfg.Memory.AutoLoad {
		// Explicit false in config: only honor it if the user
		// actually set the field. Hard to tell from a zero-value
		// bool; for v1.0 we treat zero as "use default = load".
		// This means we always load at startup. To turn it off
		// in a future v1.1, switch AutoLoad to a *bool.
		autoLoad = true
	}
	_ = autoLoad
	if userLT != nil {
		if err := userLT.Load(func(line int, msg string) {
			if logger != nil {
				logger.InfoStdout("MEMORY", fmt.Sprintf("user-level line %d: %s", line, msg))
			}
		}); err != nil {
			if logger != nil {
				logger.InfoStdout("MEMORY", fmt.Sprintf("user-level load failed: %v (continuing empty)", err))
			}
			userLT = nil
		}
	}
	if projLT != nil {
		if err := projLT.Load(func(line int, msg string) {
			if logger != nil {
				logger.InfoStdout("MEMORY", fmt.Sprintf("project-level line %d: %s", line, msg))
			}
		}); err != nil {
			if logger != nil {
				logger.InfoStdout("MEMORY", fmt.Sprintf("project-level load failed: %v (continuing empty)", err))
			}
			projLT = nil
		}
	}

	mgr := memorypkg.NewManager(working, userLT, projLT)
	if err := mgr.SeedFromLongTerm(); err != nil {
		if logger != nil {
			logger.InfoStdout("MEMORY", fmt.Sprintf("seed failed: %v", err))
		}
	}

	if logger != nil {
		logger.InfoStdout("MEMORY", fmt.Sprintf("loaded: %d working, %d user-level, %d project-level",
			working.Size(),
			entryCount(userLT),
			entryCount(projLT),
		))
	}
	return mgr
}

// entryCount returns the size of a LongTermMemory or 0 if nil.
func entryCount(lt *memorypkg.LongTermMemory) int {
	if lt == nil {
		return 0
	}
	return lt.Size()
}

// Run is qcli's top-level entry point. It parses flags, loads config,
// sets up the logger/adapter/skills/sandbox/loop, then branches to
// either -chat mode or the interactive TUI. Returns the process exit
// code (0 on success, 1 on user error, 2 on a known misconfiguration).
func Run(args []string) int {
	fv, err := parseFlags(args)
	if err != nil {
		// flag.ContinueOnError already printed the error; just exit.
		return 2
	}

	// Load config (CLI flags applied on top of env overrides).
	cfg, err := config.Load(*fv.configPath, nil)
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "warning: failed to load config.yaml: %v\n", err)
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	cfg.ApplyFlags(fv.provider, fv.model, fv.baseURL, fv.apiKey, fv.logFile, fv.debug)

	// Resolve effective provider with sensible default.
	if cfg.Provider == "" {
		cfg.Provider = "mock"
	}

	logger := setupLogger(cfg)
	if cfg.Debug {
		logger.Debug("MAIN", fmt.Sprintf("provider=%s model=%s baseURL=%s", cfg.Provider, cfg.Model, cfg.BaseURL))
	}

	adapter, errMsg, exitCode := buildAdapter(cfg, logger)
	if errMsg != "" {
		fmt.Fprintln(os.Stderr, errMsg)
		if exitCode == 0 {
			exitCode = 1
		}
		return exitCode
	}

	// Memory must be installed BEFORE the skill registry so the
	// memory skill can bind to the Manager.
	memMgr := installMemory(cfg, logger)
	defer func() {
		// AutoSave defaults to true; we treat a zero value as
		// "save on shutdown" so the default is the safe one.
		if !cfg.Memory.AutoSave && cfg.Memory.AutoSave == false {
			// No-op: explicit false, user opted out. (Go zero
			// value is false so we can't tell; v1.0 always saves
			// to match the safe default. Use *bool in v1.1 if
			// someone really needs to turn it off.)
		}
		if err := memMgr.FlushAtShutdown(); err != nil {
			if logger != nil {
				logger.InfoStdout("MEMORY", fmt.Sprintf("flush at shutdown: %v", err))
			}
		}
	}()

	// Context manager goes BEFORE the loop and the skill
	// registry so the loop can wire SetContextManager before
	// buildMessages first runs, and so the compact skill has
	// both the manager and the loop to bind to.
	ctxMgr, summarizer := installContextManager(cfg, adapter, logger)

	// Loop first (no built-in skills yet) so we can pass it
	// to the compact skill constructor. Plan C streaming is
	// honored here.
	loop := agent.NewLoop(adapter, logger)
	loop.SetMemory(memMgr)
	loop.SetStreaming(cfg.LLM.Streaming)
	if cfg.LLM.Streaming {
		logger.InfoStdout("MAIN", "streaming mode: enabled (Plan C — first LLM call streams; continuations non-stream)")
	}
	if ctxMgr != nil {
		loop.SetContextManager(ctxMgr, summarizer)
	}
	// Load prompt fragments from disk and wire them into the loop.
	// If cfg.Prompts.Dir is empty, the loop falls back to its
	// hardcoded BuildSystemPrompt (v0.5 behavior).
	if sysMsgs := loadSystemPrompts(cfg, logger); len(sysMsgs) > 0 {
		loop.SetSystemMessages(sysMsgs)
		if cfg.Prompts.Dir != "" {
			logger.InfoStdout("MAIN", fmt.Sprintf("prompts loaded: %d fragment(s) from %s", len(sysMsgs), cfg.Prompts.Dir))
		}
	}

	// Skills last (they read from the now-fully-configured
	// loop, context manager, and subagent preset table).
	registerBuiltInSkills(memMgr, cfg, adapter, loop, ctxMgr, summarizer, logger)
	installSandbox(cfg)

	ctx := context.Background()
	if *fv.chatMessage != "" {
		return RunChatMode(ctx, loop, logger, *fv.chatMessage, *fv.streamingOverride)
	}

	// Interactive TUI.
	ui.New(logger, loop).Run(ctx)
	return 0
}
