package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/logging"
	memorypkg "github.com/example/qcli/internal/memory"
	"github.com/example/qcli/internal/skill"
	qcontext "github.com/example/qcli/internal/context"
)

// reThink matches <think>...</think> thinking blocks.
var reThink = regexp.MustCompile(`<think>[\s\S]*?</think>`)

// Turn tracks a single exchange (user → LLM → optional tool → LLM).
type Turn struct {
	UserMsg    string
	LLMResp    string
	ToolName   string
	ToolResult string
}

// Loop is the core ReAct/Agent Loop.
type Loop struct {
	adapter   llm.Adapter
	logger    *logging.Logger
	history   []llm.Message
	maxTurns  int
	streaming bool // when true, the FIRST LLM call per turn uses SSE streaming;
	//            continuation calls (after a tool result) always go NonStreaming
	//            because the model typically returns a short reply and we need
	//            the full payload atomically to feed the next tool call.

	// systemMessages are the prompt fragments loaded from disk at
	// startup (see internal/prompt). They are prepended to every
	// LLM call by buildMessages. If empty (zero value), buildMessages
	// falls back to BuildSystemPrompt() for backward compatibility.
	systemMessages []llm.Message

	// MaxHistoryMessages bounds the conversation history size. When the
	// history grows past this limit, the oldest non-system messages are
	// truncated at the start of each turn. Default 50. Set to 0 to
	// disable truncation (NOT recommended: a long session will hit the
	// LLM's context window limit and the model will start losing track
	// of the conversation).
	MaxHistoryMessages int

	// memory is the in-process fact store. Wired by main at startup
	// (after Load); nil-safe so unit tests that build a Loop directly
	// do not need to set it.
	memory *memorypkg.Manager

	// parentDepth is the nesting depth of this loop in a
	// sub-agent hierarchy. The root (parent) loop is depth 0;
	// a sub-agent spawned by the parent is depth 1; a sub-sub
	// agent is depth 2; etc. The subagent package refuses
	// to spawn when the would-be child's depth would exceed
	// 3 (i.e. parentDepth >= 3 at spawn time). This bounds
	// recursive task-skill calls and prevents runaway
	// delegation.
	parentDepth int

	// ctxMgr is the optional context-window manager. When
	// non-nil, buildMessages applies PruneToolResults and
	// MaybeCompact to the history before each LLM call. When
	// nil, buildMessages returns the raw history (v1.0-beta
	// and earlier behavior).
	//
	// The compact skill reads from and writes to l.history
	// via History()/SetHistory(); the manager itself is
	// stateless (the slice it operates on is the one the
	// loop hands it).
	ctxMgr *qcontext.Manager

	// summarizer is what ctxMgr calls when auto-compaction
	// fires. Typically LLMSummarizer; tests inject a stub.
	// Must be non-nil if ctxMgr is non-nil.
	summarizer qcontext.Summarizer
}

// NewLoop creates an Agent Loop.
func NewLoop(adapter llm.Adapter, logger *logging.Logger) *Loop {
	return &Loop{
		adapter:            adapter,
		logger:             logger,
		maxTurns:           10,
		streaming:          false,
		MaxHistoryMessages: 50,
	}
}

// SetStreaming toggles Plan C: hybrid streaming mode.
//
// true  -> first LLM call per turn goes through Adapter.Stream so the user
//
//	sees text chunks live; continuation calls (after a tool result)
//	still use NonStreaming for atomic tool-call payload.
//
// false -> all calls go through Adapter.NonStreaming (v0.5 behavior).
func (l *Loop) SetStreaming(on bool) {
	l.streaming = on
}

// IsStreaming reports whether Plan C hybrid streaming is currently
// enabled. Callers (e.g. -chat mode in main) can use this to log or
// display the active mode without poking at private state.
func (l *Loop) IsStreaming() bool {
	return l.streaming
}

// SetSystemMessages installs the prompt fragments loaded from disk.
// Pass the result of prompt.Loader.Load(). Pass nil to revert to
// the built-in default (BuildSystemPrompt). Each call replaces the
// previous bundle; there is no merge.
func (l *Loop) SetSystemMessages(messages []llm.Message) {
	l.systemMessages = messages
}

// SetMemory wires the persistent fact store. Called once at
// startup (in cli/root.go) after the JSONL files have been
// loaded. Pass nil to disable memory for the rest of the session
// (useful for tests that want to keep the loop pure).
func (l *Loop) SetMemory(m *memorypkg.Manager) {
	l.memory = m
}

// SetParentDepth records the nesting depth of this loop in a
// sub-agent tree. 0 = the user-facing root loop; 1 = first-level
// sub-agent; 2 = second-level; 3+ is rejected at spawn time by
// the subagent package. The subagent.Spawn helper calls this
// automatically when building a child loop.
func (l *Loop) SetParentDepth(d int) {
	l.parentDepth = d
}

// ParentDepth returns this loop's nesting depth. The task skill
// reads this to decide whether further delegation is allowed.
func (l *Loop) ParentDepth() int {
	return l.parentDepth
}

// Logger returns the loop's logger. May be nil if the loop was
// constructed without one (test-only). The subagent package
// uses this to share a single logger with the child loop so
// child activity shows up in the same log stream.
func (l *Loop) Logger() *logging.Logger {
	return l.logger
}

// SystemMessages returns the prompt fragment bundle previously
// installed by SetSystemMessages, or nil if the loop is using
// the hardcoded default. The subagent package uses this to
// share the parent's prompt fragments with the child (so the
// child inherits project conventions, style guide, etc.).
func (l *Loop) SystemMessages() []llm.Message {
	return l.systemMessages
}

// SetMaxTurns sets the maximum number of LLM↔tool cycles the
// loop will run before bailing. Used by the subagent package to
// cap child loops at the preset's MaxTurns. A value <= 0 is
// ignored (the loop keeps its current setting).
func (l *Loop) SetMaxTurns(n int) {
	if n > 0 {
		l.maxTurns = n
	}
}

// History returns a copy of the loop's message history. Used
// by the compact skill to read the full history before
// deciding whether to compact. Returns a copy (not a slice
// header) so callers cannot accidentally mutate the loop's
// state via the returned slice.
func (l *Loop) History() []llm.Message {
	if len(l.history) == 0 {
		return nil
	}
	out := make([]llm.Message, len(l.history))
	copy(out, l.history)
	return out
}

// SetHistory replaces the loop's message history. Used by
// the compact skill to install a compacted slice in place
// of the original. The slice is copied so the caller's
// backing array cannot mutate the loop's state.
func (l *Loop) SetHistory(messages []llm.Message) {
	if len(messages) == 0 {
		l.history = nil
		return
	}
	l.history = make([]llm.Message, len(messages))
	copy(l.history, messages)
}

// SetContextManager wires the context-window manager and its
// summarizer. Pass a nil mgr to disable the auto-compaction
// path (v1.0-beta behavior). The summarizer is ignored when
// mgr is nil; it MUST be non-nil if mgr is non-nil — passing
// a non-nil mgr with a nil summarizer is a programming error
// and will surface as a "compact: summarizer" error on the
// first auto-compaction.
func (l *Loop) SetContextManager(mgr *qcontext.Manager, summarizer qcontext.Summarizer) {
	l.ctxMgr = mgr
	l.summarizer = summarizer
}

// Memory returns the fact store, or nil if SetMemory was never
// called. The memory skill uses this to look up the manager
// without going through the registry (which would be a circular
// dependency: registry -> skill -> memory -> manager).
func (l *Loop) Memory() *memorypkg.Manager {
	return l.memory
}

// hasPriorToolResult reports whether the conversation history already
// contains a role="tool" message. If so, the next LLM call is a
// continuation and should use NonStreaming for atomicity.
func (l *Loop) hasPriorToolResult() bool {
	for _, m := range l.history {
		if m.Role == "tool" {
			return true
		}
	}
	return false
}

// AddMessage appends a plain message to the conversation history.
func (l *Loop) AddMessage(role, content string) {
	l.history = append(l.history, llm.Message{Role: role, Content: content})
}

// AddAssistantMessageWithToolCalls appends an assistant message that includes tool call requests.
// This is needed for MiniMax/OpenAI to correlate tool results with the original tool_calls.
// The content is stripped of <think>...</think> tags for compatibility.
func (l *Loop) AddAssistantMessageWithToolCalls(content string, toolCalls []llm.ToolCall) {
	// Strip <think>...</think> tags which cause issues with MiniMax API
	cleanContent := stripThinkTags(content)
	l.history = append(l.history, llm.Message{
		Role:      "assistant",
		Content:   cleanContent,
		ToolCalls: toolCalls,
	})
}

// stripThinkTags removes <think>...</think> blocks from content.
// MiniMax uses <think> tags for reasoning which can cause issues when
// the content is sent back in continuation requests.
func stripThinkTags(content string) string {
	// Remove <think>...</think> blocks (non-greedy)
	result := reThink.ReplaceAllString(content, "")
	// Also handle thinking tags that might have been converted to HTML entities
	result = strings.ReplaceAll(result, "&lt;think&gt;", "")
	result = strings.ReplaceAll(result, "&lt;/think&gt;", "")
	result = strings.ReplaceAll(result, "\\u003cthink\\u003e", "")
	result = strings.ReplaceAll(result, "\\u003c/think\\u003e", "")
	return strings.TrimSpace(result)
}

// stripNonASCII removes non-ASCII characters from s.
// PowerShell output may contain OEM-encoded box characters that cause
// API errors when included in tool result content.
func stripNonASCII(s string) string {
	var buf strings.Builder
	for _, r := range s {
		if r >= 32 && r < 127 {
			buf.WriteRune(r)
		} else {
			buf.WriteRune(' ')
		}
	}
	return buf.String()
}

// AddToolResult appends a tool result message (role=tool).
// MiniMax/OpenAI API expects: {"role":"tool","tool_call_id":"xxx","content":"result"}
func (l *Loop) AddToolResult(toolCallID, output string) {
	l.history = append(l.history, llm.Message{
		Role:       "tool",
		ToolCallID: toolCallID,
		Content:    output,
	})
}

// ClearHistory resets conversation history.
func (l *Loop) ClearHistory() {
	l.history = []llm.Message{}
}

// Run executes one full turn, returning the final assistant text plus
// a one-element Turn slice for backward compatibility.
//
// The first LLM call per turn uses SSE streaming when Loop.streaming is
// true AND there is no prior tool result in history (Plan C hybrid
// mode). All continuation calls (after a tool result) always go
// through NonStreaming so we receive the complete payload atomically
// and can feed the next tool result without race conditions.
//
// PR1-robustness: Run is now a thin shim over the same runTurn that
// RunOnce uses. This eliminates a parallel, slightly-buggy loop that
// was serialising parallel tool_calls (one LLM call per call instead
// of one LLM call per batch).
func (l *Loop) Run(ctx context.Context, userInput string) (string, []Turn, error) {
	turn := Turn{UserMsg: userInput}
	l.AddMessage("user", userInput)

	// TUI consumes text via logger.StreamWrite and tool events via
	// logger.Result. Adapt those into the Hooks shape so we can
	// share runTurn with RunOnce.
	hooks := Hooks{
		OnTextChunk: func(text string) {
			if l.logger != nil {
				l.logger.StreamWrite(text)
			}
		},
		OnToolCall: func(name, _, result string) {
			// turn.ToolName/Result are single-field — they hold the
			// last tool event of the turn. For multi-tool batches we
			// accept that the return value only describes the
			// final tool; the LLM's full response is in the
			// returned string anyway.
			turn.ToolName = name
			turn.ToolResult = result
		},
	}

	resp, err := l.runTurn(ctx, hooks)
	if err != nil {
		return "", nil, err
	}
	turn.LLMResp = resp
	return resp, []Turn{turn}, nil
}

// runStreaming drains the Adapter.Stream channel and assembles the
// complete response (content + tool_calls) for Plan C.
//
// The adapter contract is:
//   - Text chunks are emitted progressively; we forward each to
//     Logger.StreamWrite so the TUI can render them in real time.
//   - Tool-call chunks are emitted LAST (after any text), and carry the
//     fully accumulated arguments. We capture the final tool-call
//     payload here so the rest of the agent loop can dispatch it
//     exactly like a NonStreaming response.
//
// ctx cancellation (e.g. ESC) is honored both at the adapter level
// (the adapter closes its channel) and at the select below — we exit
// promptly when the channel closes.
func (l *Loop) runStreaming(ctx context.Context, schemas []llm.ToolDefinition) ([]llm.ToolCall, string, error) {
	ch, cancel, err := l.adapter.Stream(ctx, l.buildMessages(), schemas)
	if err != nil {
		return nil, "", fmt.Errorf("Stream error: %w", err)
	}
	defer cancel()

	var content strings.Builder
	var toolCalls []llm.ToolCall
	for chunk := range ch {
		// Forward incremental text to the TUI stream sink.
		if chunk.Content != "" {
			content.WriteString(chunk.Content)
			if l.logger != nil {
				l.logger.StreamWrite(chunk.Content)
			}
		}
		// Capture tool_calls; the final chunk in the stream carries
		// the complete accumulated arguments.
		if len(chunk.ToolCalls) > 0 {
			toolCalls = chunk.ToolCalls
		}
		// Honor ctx cancellation even if the adapter hasn't closed yet.
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
	}
	return toolCalls, content.String(), nil
}

// Hooks lets non-TUI callers (notably the `-chat` non-interactive
// mode) observe the agent loop as it runs, without going through
// the Bubble Tea TUI. All hooks are optional; nil values are
// treated as no-ops.
type Hooks struct {
	// OnTextChunk is invoked for each text fragment produced by the
	// LLM. In streaming mode (Plan C) this fires multiple times per
	// turn so callers can render text live. In non-streaming mode
	// it fires exactly once per LLM call, with the full content.
	OnTextChunk func(text string)

	// OnToolCall is invoked AFTER a tool finishes executing. The
	// result string is the skill's output (or an error message).
	OnToolCall func(name, args, result string)
}

// RunOnce executes one full turn end-to-end (one or more
// LLM + tool cycles, until a final answer is produced or
// maxTurns is hit) and emits observable events to hooks as they
// happen. Returns the final assistant text and any error.
//
// This is the non-interactive counterpart of Run(), used by
// `qcli -chat <message>` for scripting and smoke tests. Unlike
// Run(), it does not loop over multiple user inputs — it
// processes exactly one user message and exits.
func (l *Loop) RunOnce(ctx context.Context, userMessage string, hooks Hooks) (string, error) {
	l.AddMessage("user", userMessage)
	return l.runTurn(ctx, hooks)
}

// runTurn drives the LLM↔tool loop until a final answer or maxTurns.
// It honors Plan C: first LLM call per turn streams (when enabled
// AND no prior tool result exists); continuation calls always
// use NonStreaming for atomic tool-call payload.
func (l *Loop) runTurn(ctx context.Context, hooks Hooks) (string, error) {
	schemas := skill.GetSchemas()

	// PR1-robustness: bound history size. Without this, a long
	// session will eventually hit the LLM's context window and the
	// model will start losing track of earlier messages.
	l.truncateHistoryIfNeeded()
	for turn := 0; turn < l.maxTurns; turn++ {
		// Plan C dispatch: stream only on the FIRST LLM call per turn.
		// Continuations (after a tool result) always use NonStreaming.
		useStream := l.streaming && !l.hasPriorToolResult()
		var content string
		var toolCalls []llm.ToolCall
		var err error
		if useStream {
			l.logger.Debug("AGENT", "first call: using SSE Stream (Plan C)")
			content, toolCalls, err = l.runStreamingWithHooks(ctx, schemas, hooks)
		} else {
			l.logger.Debug("AGENT", "using NonStreaming")
			toolCalls, content, err = l.adapter.NonStreaming(ctx, l.buildMessages(), schemas)
			// For parity with the streaming path, emit the full content
			// as a single chunk hook so callers can render it uniformly.
			if err == nil && content != "" && hooks.OnTextChunk != nil {
				hooks.OnTextChunk(content)
			}
		}
		if err != nil {
			return "", fmt.Errorf("LLM call error: %w", err)
		}

		// Record this assistant turn. If tool calls are present, the
		// message must include them so the next LLM call can correlate
		// the tool result.
		l.AddAssistantMessageWithToolCalls(content, toolCalls)

		// No more tool calls — this is the final answer.
		if len(toolCalls) == 0 {
			return content, nil
		}

		// Execute tool calls one at a time (MiniMax constraint) and
		// append each result so the next LLM call sees a single
		// tool message per call.
		for _, tc := range toolCalls {
			l.logger.Info("TOOL", fmt.Sprintf("calling skill %q with input %s", tc.ToolName(), truncate(tc.Arguments(), 200)))
			s, ok := skill.Get(tc.ToolName())
			var result string
			if !ok {
				result = fmt.Sprintf("error: skill %q not found", tc.ToolName())
			} else {
				r, e := s.Execute(ctx, tc.Arguments())
				if e != nil {
					result = fmt.Sprintf("error: %v", e)
				} else {
					result = r
				}
			}
			l.logger.Result("TOOL", fmt.Sprintf("%s result: %s", tc.ToolName(), truncate(result, 200)))

			// Sanitize for API compat (mirror Run()'s logic).
			if len(result) > 300 {
				result = result[:300] + "...[truncated]"
			}
			result = strings.ReplaceAll(result, "\r\n", " ")
			result = strings.ReplaceAll(result, "\n", " ")
			result = strings.ReplaceAll(result, "\t", " ")
			result = stripNonASCII(result)

			l.AddToolResult(tc.ID, result)
			if hooks.OnToolCall != nil {
				hooks.OnToolCall(tc.ToolName(), tc.Arguments(), result)
			}
		}
	}
	return "", fmt.Errorf("max turns (%d) exceeded", l.maxTurns)
}

// runStreamingWithHooks is runStreaming's cousin: in addition to
// assembling the full response, it forwards each text chunk to
// hooks.OnTextChunk so non-TUI callers (e.g. -chat mode) can render
// text live.
//
// IMPORTANT: this method does NOT call logger.StreamWrite, because
// hooks.OnTextChunk is the canonical sink for chunks in this path.
// The TUI uses runStreaming (without hooks), which DOES call
// StreamWrite. Splitting the two prevents the same chunk from being
// printed to stdout twice.
func (l *Loop) runStreamingWithHooks(ctx context.Context, schemas []llm.ToolDefinition, hooks Hooks) (string, []llm.ToolCall, error) {
	ch, cancel, err := l.adapter.Stream(ctx, l.buildMessages(), schemas)
	if err != nil {
		return "", nil, fmt.Errorf("Stream error: %w", err)
	}
	defer cancel()

	var content strings.Builder
	var toolCalls []llm.ToolCall
	for chunk := range ch {
		if chunk.Content != "" {
			content.WriteString(chunk.Content)
			if hooks.OnTextChunk != nil {
				hooks.OnTextChunk(chunk.Content)
			}
		}
		if len(chunk.ToolCalls) > 0 {
			toolCalls = chunk.ToolCalls
		}
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
	}
	return content.String(), toolCalls, nil
}

// buildMessages constructs the message list sent to the LLM.
//
// If systemMessages was set via SetSystemMessages, those are
// prepended (in order). Otherwise we fall back to the single
// hardcoded BuildSystemPrompt string so a Loop without a prompt
// loader still works (e.g. unit tests that pre-date the loader).
//
// User / assistant / tool messages come from history. System
// messages are NEVER stored in history — they live in
// systemMessages, so buildMessages is the only place that
// composes the full LLM payload.
//
// If a context manager is wired (SetContextManager), it is
// applied to the history here. The manager returns the
// (possibly pruned, possibly compacted) slice; we do NOT
// write the result back to l.history because that would
// mean every auto-compaction DURING A SINGLE LLM CALL
// would shrink the history, and a later call would
// already see the short slice. Compaction is durable only
// when the compact skill installs it (via SetHistory).
func (l *Loop) buildMessages() []llm.Message {
	system := l.systemMessages
	if len(system) == 0 {
		// Backward compat: build a one-message system block from
		// the legacy hardcoded prompt. This keeps the agent
		// package usable in isolation (tests, library users).
		system = []llm.Message{{Role: "system", Content: l.BuildSystemPrompt()}}
	}
	if len(l.history) == 0 {
		return append([]llm.Message(nil), system...)
	}
	history := l.history
	if l.ctxMgr != nil {
		prepared, _, err := l.ctxMgr.PrepareForCall(context.Background(), history, l.summarizer)
		if err != nil {
			// Auto-compaction error: log and fall back
			// to the original history. We do NOT abort
			// the turn — a missing summary is a soft
			// problem, the model can still answer.
			if l.logger != nil {
				l.logger.InfoStdout("CONTEXT", fmt.Sprintf("auto-compact failed: %v (continuing with full history)", err))
			}
		} else {
			history = prepared
		}
	}
	out := make([]llm.Message, 0, len(system)+len(history))
	out = append(out, system...)
	out = append(out, history...)
	return out
}

// truncateHistoryIfNeeded drops the oldest non-system messages when
// the history grows past Loop.MaxHistoryMessages. The system prompt
// is always preserved (it's added by buildMessages, not stored in
// history). The truncation is a soft cut at message boundaries; we
// keep at least the most recent user/assistant/tool sequence intact
// so the model always sees the current "exchange".
//
// PR1-robustness: bounds the per-turn payload sent to the LLM and
// prevents context-window overflow on long sessions.
func (l *Loop) truncateHistoryIfNeeded() {
	if l.MaxHistoryMessages <= 0 || len(l.history) <= l.MaxHistoryMessages {
		return
	}
	// Drop the oldest excess. This is intentionally naive — we
	// could later implement "summarize first N messages into a
	// single system message", but for now trimming is good enough
	// and predictable.
	excess := len(l.history) - l.MaxHistoryMessages
	if l.logger != nil {
		l.logger.Debug("AGENT", fmt.Sprintf("truncating history: dropping %d oldest messages (cap=%d, had=%d)",
			excess, l.MaxHistoryMessages, len(l.history)))
	}
	l.history = l.history[excess:]
}

// BuildSystemPrompt is the legacy hardcoded fallback. New code should
// load prompts via internal/prompt and call SetSystemMessages. This
// function is kept so:
//   1. The agent package compiles in isolation (no prompt import
//      cycle).
//   2. Tests that don't care about prompt content can still spin up
//      a Loop without going through the loader.
func (l *Loop) BuildSystemPrompt() string {
	var sb strings.Builder
	sb.WriteString("You are a helpful CLI assistant with access to tools.\n\n")
	sb.WriteString("## Available Tools\n")
	skills := skill.List()
	for _, s := range skills {
		sb.WriteString(fmt.Sprintf("### %s\n%s\n", s.Name(), s.Description()))
	}
	sb.WriteString("\nWhen using tools, respond with a JSON object matching the tool's input schema.\n")
	sb.WriteString("Tool results will be provided inline. Do not explain that you are using a tool.\n")
	return sb.String()
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
