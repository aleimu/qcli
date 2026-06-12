package agent

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/logging"
	"github.com/example/qcli/internal/skill"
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
}

// NewLoop creates an Agent Loop.
func NewLoop(adapter llm.Adapter, logger *logging.Logger) *Loop {
	return &Loop{
		adapter:   adapter,
		logger:    logger,
		maxTurns:  10,
		streaming: false,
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

// Run executes one full turn. The first LLM call per turn uses SSE streaming
// when Loop.streaming is true AND there is no prior tool result in history
// (Plan C hybrid mode). All continuation calls (after a tool result) always
// go through NonStreaming so we receive the complete payload atomically and
// can feed the next tool result without race conditions.
func (l *Loop) Run(ctx context.Context, userInput string) (string, []Turn, error) {
	turn := Turn{UserMsg: userInput}
	l.AddMessage("user", userInput)

	schemas := skill.GetSchemas()
	l.logger.Debug("AGENT", fmt.Sprintf("messages to LLM (%d), tools (%d)", len(l.history), len(schemas)))

	// Plan C dispatch: stream only on the FIRST LLM call per turn.
	// Continuations (after a tool result) always use NonStreaming.
	useStream := l.streaming && !l.hasPriorToolResult()
	var toolCalls []llm.ToolCall
	var content string
	var err error
	if useStream {
		l.logger.Debug("AGENT", "first call: using SSE Stream (Plan C)")
		toolCalls, content, err = l.runStreaming(ctx, schemas)
	} else {
		l.logger.Debug("AGENT", "using NonStreaming")
		toolCalls, content, err = l.adapter.NonStreaming(ctx, l.buildMessages(), schemas)
	}
	if err != nil {
		l.logger.Debug("AGENT", fmt.Sprintf("LLM call error: %v", err))
		return "", nil, fmt.Errorf("LLM call error: %w", err)
	}

	// Print the text content. Streaming path already writes chunks via
	// StreamWrite inside runStreaming; we still log to INFO/result streams
	// here for parity with the NonStreaming path.
	if content != "" {
		l.logger.Info("LLM", content)
		if !useStream {
			l.logger.StreamWrite(content)
		}
	}

	l.logger.Debug("AGENT", fmt.Sprintf("tool_calls received: %d", len(toolCalls)))

	// Handle tool calls ONE AT A TIME.
	// MiniMax requires: each tool result sent separately, followed by continuation.
	for len(toolCalls) > 0 {
		// Process only the FIRST tool call this turn
		tc := toolCalls[0]
		l.logger.Info("TOOL", fmt.Sprintf("calling skill %q with input %s", tc.ToolName(), truncate(tc.Arguments(), 200)))

		s, ok := skill.Get(tc.ToolName())
		var result string
		if !ok {
			result = fmt.Sprintf("error: skill %q not found", tc.ToolName())
		} else {
			var err error
			result, err = s.Execute(ctx, tc.Arguments())
			if err != nil {
				result = fmt.Sprintf("error: %v", err)
			}
		}
		turn.ToolName = tc.ToolName()
		turn.ToolResult = result
		l.logger.Result("TOOL", fmt.Sprintf("%s result: %s", tc.ToolName(), truncate(result, 200)))

			// Truncate tool result to avoid API issues with very long outputs
			if len(result) > 300 {
				result = result[:300] + "...[truncated]"
			}
			// Replace newlines/special chars for API compatibility
			result = strings.ReplaceAll(result, "\r\n", " ")
			result = strings.ReplaceAll(result, "\n", " ")
			result = strings.ReplaceAll(result, "\t", " ")
			// Remove non-ASCII characters (PowerShell output can contain OEM box chars)
			result = stripNonASCII(result)

		// Add assistant message (with ONLY this tool call) and tool result
		l.AddAssistantMessageWithToolCalls(content, []llm.ToolCall{tc})
		l.AddToolResult(tc.ID, result)

		// Continue with tool result — get model's next response
		l.logger.Debug("AGENT", "calling NonStreaming with tool result...")
		newToolCalls, newContent, err := l.adapter.NonStreaming(ctx, l.buildMessages(), schemas)
		if err != nil {
			l.logger.Debug("AGENT", fmt.Sprintf("continue NonStreaming error: %v", err))
			break
		}
		if newContent != "" {
			l.logger.Info("LLM", newContent)
			l.logger.StreamWrite(newContent)
		}

		// Move to next iteration with updated state
		toolCalls = newToolCalls
		content = newContent
	}

	turn.LLMResp = content
	return turn.LLMResp, []Turn{turn}, nil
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
func (l *Loop) buildMessages() []llm.Message {
	systemPrompt := l.BuildSystemPrompt()
	if len(l.history) == 0 {
		return []llm.Message{{Role: "system", Content: systemPrompt}}
	}
	if len(l.history) == 1 && l.history[0].Role == "user" {
		return []llm.Message{
			{Role: "system", Content: systemPrompt},
			l.history[0],
		}
	}
	return l.history
}

// BuildSystemPrompt creates a dynamic system prompt with environment context and skill descriptions.
func (l *Loop) BuildSystemPrompt() string {
	var sb strings.Builder
	sb.WriteString("You are a helpful CLI assistant with access to tools.\n\n")

	// Environment context
	sb.WriteString("## Environment\n")
	sb.WriteString(fmt.Sprintf("- OS: %s/%s\n", runtime.GOOS, runtime.GOARCH))
	if cwd, err := os.Getwd(); err == nil {
		sb.WriteString(fmt.Sprintf("- Current directory: %s\n", cwd))
	}
	if user, err := os.UserHomeDir(); err == nil {
		sb.WriteString(fmt.Sprintf("- Home directory: %s\n", user))
	}
	sb.WriteString(fmt.Sprintf("- Go version: %s\n", runtime.Version()))
	sb.WriteString("\n")

	// Available tools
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
