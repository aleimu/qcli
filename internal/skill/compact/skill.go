// Package compact exposes the `compact` skill: a manually
// triggered context-window discipline tool the LLM can call
// when it feels the conversation is becoming noisy.
//
// Three scopes:
//
//   - "all"           (default) — prune tool results, then
//                      compact older messages via LLM summary.
//   - "recent"        — like "all" but uses keep_recent=N
//                      from the call (overrides the policy).
//   - "tool_results"  — only run PruneToolResults, no LLM
//                      call. Cheapest; good for "I just
//                      looked at a 50K-char log and I do
//                      not need it verbatim".
//
// The LLM-visible description is the contract; we keep it
// short and decision-oriented ("use when the conversation
// is becoming noisy") because over-using compact is just
// as bad as under-using it (each call costs an LLM round
// trip and may lose nuance).
package compact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/example/qcli/internal/agent"
	qcontext "github.com/example/qcli/internal/context"
	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/skill"
)

// Skill is the compact tool. It is constructed once at
// startup and registered with the global skill registry.
// The Loop, context manager, and summarizer are wired at
// construction; the skill itself holds no per-call state.
type Skill struct {
	loop       *agent.Loop
	mgr        *qcontext.Manager
	summarizer qcontext.Summarizer
}

// New constructs the skill. All three dependencies are
// expected to be non-nil:
//
//   - loop:   what we read/write history on.
//   - mgr:    the policy + algorithm.
//   - summarizer: the LLM-backed function the manager
//                calls when auto-compaction fires.
//
// Passing a nil summarizer is allowed but degrades the
// skill to "tool_results only" — Execute will return a
// clear error for the other scopes. This lets the
// integration test setup run without an LLM stub.
func New(loop *agent.Loop, mgr *qcontext.Manager, summarizer qcontext.Summarizer) *Skill {
	return &Skill{loop: loop, mgr: mgr, summarizer: summarizer}
}

// Compile-time interface check. The skill package
// interface is name/description/execute/schema; compact
// must satisfy it.
var _ skill.Skill = (*Skill)(nil)

// Name returns the skill name. The LLM calls it as
// "compact" in its tool_call.
func (s *Skill) Name() string { return "compact" }

// Description is the LLM-facing prompt. Keep it terse but
// explicit about the WHEN.
func (s *Skill) Description() string {
	return "Manually compact the conversation history. Use when " +
		"the context is becoming noisy or unfocused, when the " +
		"user asks to 'compress' or 'summarize', or before a " +
		"long-running task to free up room. Three scopes: " +
		"'all' (default) prunes tool results AND summarizes " +
		"older turns via an LLM call; 'recent' is like 'all' " +
		"but honors an explicit keep_recent=N override; " +
		"'tool_results' only prunes large tool outputs (no LLM " +
		"call, cheap). Returns a one-line summary of what " +
		"happened (tokens saved, etc.)."
}

// args is the JSON shape the LLM sends us.
type args struct {
	// Scope is one of "all" / "recent" / "tool_results".
	// Empty is treated as "all" (the most common case).
	Scope string `json:"scope,omitempty"`

	// KeepRecent overrides the policy's KeepRecentMessages
	// for the "recent" scope. Ignored on other scopes.
	// 0 = use the policy default.
	KeepRecent int `json:"keep_recent,omitempty"`
}

// ToolSchema returns the OpenAI function-calling schema.
// The "scope" field is an enum to give the LLM a clear
// choice rather than letting it invent strings.
func (s *Skill) ToolSchema() llm.ToolDefinition {
	return llm.NewFunctionTool(
		"compact",
		s.Description(),
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"scope": map[string]any{
					"type":        "string",
					"enum":        []string{"all", "recent", "tool_results"},
					"description": "What to compact. Default 'all' (prune + summarize). 'recent' is like 'all' but honors keep_recent. 'tool_results' is prune-only (no LLM call).",
				},
				"keep_recent": map[string]any{
					"type":        "integer",
					"description": "Override the keep_recent_messages policy for this call (only used with scope='recent'). Must be >= 1.",
				},
			},
			"required": []string{},
		},
	)
}

// Execute dispatches by scope. All three paths end with
// SetHistory (when changes were made) so the next LLM call
// sees the compacted state.
func (s *Skill) Execute(ctx context.Context, input string) (string, error) {
	if s.loop == nil || s.mgr == nil {
		return "", errors.New("compact: skill not wired (nil loop or mgr)")
	}
	// Empty input is valid (the LLM may call compact() with
	// no arguments, defaulting to scope=all).
	var a args
	if strings.TrimSpace(input) != "" {
		if err := json.Unmarshal([]byte(input), &a); err != nil {
			return "", fmt.Errorf("compact: invalid JSON: %w", err)
		}
	}
	scope := a.Scope
	if scope == "" {
		scope = "all"
	}
	switch scope {
	case "tool_results":
		// Allowed even without a summarizer — cheap path.
		return s.scopeToolResults()
	case "all":
		if s.summarizer == nil {
			return "", errors.New("compact: scope='all' requires a summarizer (skill constructed with nil summarizer)")
		}
		return s.run(ctx, s.mgr.Policy().KeepRecentMessages)
	case "recent":
		if s.summarizer == nil {
			return "", errors.New("compact: scope='recent' requires a summarizer")
		}
		if a.KeepRecent < 1 {
			return "", fmt.Errorf("compact: scope='recent' requires keep_recent >= 1 (got %d)", a.KeepRecent)
		}
		return s.run(ctx, a.KeepRecent)
	default:
		return "", fmt.Errorf("compact: unknown scope %q (want all/recent/tool_results)", scope)
	}
}

// run is the shared "all" / "recent" path. It calls the
// manager's PrepareForCall (which prunes AND compacts in
// one pass) on a copy of the policy with the override
// keep_recent; then it writes the result back to the
// loop's history so the next LLM call sees the compacted
// state.
func (s *Skill) run(ctx context.Context, keep int) (string, error) {
	history := s.loop.History()
	if len(history) == 0 {
		return "compact: nothing to compact (history empty)", nil
	}
	beforeTokens := qcontext.EstimateTokens(history)

	pol := s.mgr.Policy()
	pol.KeepRecentMessages = keep
	tmpMgr := qcontext.NewManager(pol)

	prepared, _, err := tmpMgr.PrepareForCall(ctx, history, s.summarizer)
	if err != nil {
		return "", fmt.Errorf("compact: %w", err)
	}
	if !contentChanged(history, prepared) {
		return fmt.Sprintf("compact: nothing to do (estimated %d tokens, under threshold)", beforeTokens), nil
	}
	s.loop.SetHistory(prepared)
	afterTokens := qcontext.EstimateTokens(prepared)
	reduction := 0
	if beforeTokens > 0 {
		reduction = (beforeTokens - afterTokens) * 100 / beforeTokens
	}
	return fmt.Sprintf("compact: ~%d → ~%d tokens (%d%% reduction), %d → %d messages",
		beforeTokens, afterTokens, reduction, len(history), len(prepared)), nil
}

// scopeToolResults: prune only. No LLM call, no summary
// message. This is the cheap path; the model reaches for
// it when the previous turn was a giant cat.
func (s *Skill) scopeToolResults() (string, error) {
	history := s.loop.History()
	if len(history) == 0 {
		return "compact: nothing to prune (history empty)", nil
	}
	before := qcontext.EstimateTokens(history)
	pruned := qcontext.PruneToolResults(history, s.mgr.Policy().ToolResultKeepChars)
	after := qcontext.EstimateTokens(pruned)
	if !contentChanged(history, pruned) {
		return fmt.Sprintf("compact: nothing to prune (no tool result exceeded %d chars)",
			s.mgr.Policy().ToolResultKeepChars*2), nil
	}
	s.loop.SetHistory(pruned)
	return fmt.Sprintf("compact: pruned tool results, ~%d → ~%d tokens (estimated)",
		before, after), nil
}

// contentChanged is a shallow content-equality check used
// to decide whether the compact actually did something.
// We compare Role + Content because PruneToolResults
// only mutates Content; MaybeCompact replaces the slice
// wholesale (different Role, different length).
func contentChanged(a, b []llm.Message) bool {
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i].Role != b[i].Role || a[i].Content != b[i].Content {
			return true
		}
	}
	return false
}
