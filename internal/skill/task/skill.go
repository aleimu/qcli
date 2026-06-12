// Package task exposes the `task` skill: an LLM-callable
// interface to the subagent package.
//
// The LLM sees one tool, "task", with three arguments:
//
//	{
//	  "agent":     "researcher",     // preset name (must be in config)
//	  "prompt":    "list all TODO comments in this repo",
//	  "max_turns": 5                  // optional, overrides preset
//	}
//
// When the LLM calls this tool, the task skill:
//
//  1. Resolves the preset (built-in or user-defined).
//  2. Reads the calling loop's depth from ctx (set by
//     subagent.Spawn on the child).
//  3. Calls subagent.Spawn with depth = caller's depth + 1.
//  4. Returns the sub-agent's summary as the tool result.
//
// Depth chain:
//
//	root loop (depth 0) -> task skill -> subagent.Spawn(depth=1)
//	                                              |
//	                                              v
//	                                       child loop (depth 1)
//	                                              |
//	                                              v
//	                                       if child calls task: depth=2
//	                                              |
//	                                              v
//	                                       grandchild loop (depth 2)
//	                                              |
//	                                              v
//	                                       if grandchild calls task: refused (depth=3 >= MaxDepth)
//
// This gives the user-facing LLM a clean way to delegate
// self-contained tasks without polluting its own history.
package task

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/example/qcli/internal/agent/subagent"
	"github.com/example/qcli/internal/llm"
)

// Presets is the read-only view of the parent's preset map.
// The task skill does not own the presets — the parent's
// config loader (cli/root.go) builds them and passes them in.
type Presets map[string]subagent.Config

// Skill is the task tool. One instance is registered globally
// (in cli/root.go). The instance looks up presets in its
// `presets` field; calls to unknown preset names are rejected.
type Skill struct {
	// presets is the registered preset table. Read-only at
	// runtime (the table is built once at startup).
	presets Presets

	// defaultName is the preset used when the LLM omits the
	// "agent" argument. Empty means "require an explicit
	// agent" (no default). The defaults layer in
	// installSubagents picks "researcher" as the default so
	// the LLM does not have to remember to specify it.
	defaultName string

	// adapter is the LLM backend that sub-agents will use.
	// Captured at construction so the task skill does not
	// have to reach back into the parent loop (the parent's
	// adapter is, by construction, the same one we want).
	adapter llm.Adapter
}

// New constructs the task skill with the given preset table
// and adapter. The preset table is shallow-copied so a caller
// mutating the source map after New returns does not affect
// the running skill. defaultName is the preset used when the
// LLM omits "agent" in its tool_call. The adapter is shared
// with the parent loop (it is the same backend the parent is
// using) and is what every sub-agent invocation will route
// its LLM calls through.
func New(presets Presets, defaultName string, adapter llm.Adapter) *Skill {
	cp := make(Presets, len(presets))
	for k, v := range presets {
		cp[k] = v
	}
	return &Skill{presets: cp, defaultName: defaultName, adapter: adapter}
}

// Name returns the skill name (used for tool_calls and registry).
func (s *Skill) Name() string { return "task" }

// Description is what the LLM sees in the system prompt. Keep
// it tight: the model should reach for the task tool when the
// job is self-contained, not for "anything that uses tools".
func (s *Skill) Description() string {
	return "Delegate a self-contained task to an isolated sub-agent. " +
		"Use when a job needs 3+ tool calls and the user does not need " +
		"to see the intermediate steps. The sub-agent has its own context, " +
		"its own max-turns cap, and cannot modify the parent's long-term " +
		"memory. Returns a concise summary. DO NOT use for tasks that need " +
		"user decisions mid-flight, or for one-line answers."
}

// InputSchema is the JSON schema for the model's tool input.
// The "agent" field is optional (defaults to the configured
// default preset). The "prompt" field is required.
func (s *Skill) InputSchema() string {
	return `{
		"type": "object",
		"properties": {
			"agent":     {"type": "string", "description": "Preset name (e.g. 'researcher', 'coder'). Defaults to the configured default preset."},
			"prompt":    {"type": "string", "description": "The task description. The sub-agent starts cold with this prompt as its only user message."},
			"max_turns": {"type": "integer", "description": "Optional override for the preset's max_turns cap (>=1)."}
		},
		"required": ["prompt"]
	}`
}

// args is the JSON shape we unmarshal Execute's input into.
// Pointer-free slices are fine here because Execute is
// synchronous and we do not share the value across goroutines.
type args struct {
	Agent    string `json:"agent,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	MaxTurns int    `json:"max_turns,omitempty"`
}

// ToolSchema returns the OpenAI function-calling schema.
// This is what the model sees in the system prompt (via the
// tools array). The description here is what the model reads
// to decide WHEN to use the tool; it mirrors Skill.Description.
func (s *Skill) ToolSchema() llm.ToolDefinition {
	return llm.NewFunctionTool(
		"task",
		"Delegate a self-contained task to an isolated sub-agent. Use for 3+ tool calls where the user does not need to see the steps. The sub-agent has its own context, its own max-turns cap, and cannot modify the parent's long-term memory. Returns a concise summary.",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent": map[string]any{
					"type":        "string",
					"description": "Preset name (e.g. 'researcher', 'coder'). Defaults to the configured default preset.",
				},
				"prompt": map[string]any{
					"type":        "string",
					"description": "The task description. The sub-agent starts cold with this prompt as its only user message.",
				},
				"max_turns": map[string]any{
					"type":        "integer",
					"description": "Optional override for the preset's max_turns cap (>=1).",
				},
			},
			"required": []string{"prompt"},
		},
	)
}

// Execute dispatches to the subagent package. See ToolSchema
// for the schema.
//
// Returns the sub-agent's summary string on success. On error
// (unknown preset, depth-limit, child error), the returned
// string still describes the outcome so the parent LLM has
// something to act on; the error is also returned for the
// loop's logging.
func (s *Skill) Execute(ctx context.Context, input string) (string, error) {
	var a args
	if err := json.Unmarshal([]byte(input), &a); err != nil {
		return "", fmt.Errorf("task: invalid JSON: %w", err)
	}
	if strings.TrimSpace(a.Prompt) == "" {
		return "", fmt.Errorf("task: missing required field 'prompt'")
	}

	// Resolve the preset name. The LLM may omit it; we apply
	// the default then.
	name := a.Agent
	if name == "" {
		name = s.defaultName
	}
	if name == "" {
		return "", fmt.Errorf("task: missing required field 'agent' (no default preset configured)")
	}
	preset, ok := s.presets[name]
	if !ok {
		// Surface the available presets so the LLM can
		// correct itself on the next turn.
		known := make([]string, 0, len(s.presets))
		for k := range s.presets {
			known = append(known, k)
		}
		return "", fmt.Errorf("task: unknown preset %q (known: %s)", name, strings.Join(known, ", "))
	}

	// Determine the calling loop's depth. The task skill
	// reads it from ctx (set by subagent.Spawn). If the
	// caller is not a sub-agent, ctx has no loop stashed —
	// we treat that as depth 0 (root).
	callerDepth := 0
	if lp := subagent.LoopFromContext(ctx); lp != nil {
		callerDepth = lp.ParentDepth()
	}

	// Per-call overrides merged onto the preset.
	cfg := preset
	cfg.Name = name
	cfg.Depth = callerDepth
	if a.MaxTurns > 0 {
		cfg.MaxTurns = a.MaxTurns
	}

	// The skill interface has no parent-loop reference, but
	// subagent.Spawn needs one to inherit the adapter,
	// logger, and memory. We read it from ctx (same source
	// as the depth lookup above). If there is no loop in
	// ctx, the task skill was registered in a context
	// without subagent plumbing — refuse with a clear error.
	parentLoop := subagent.LoopFromContext(ctx)
	if parentLoop == nil {
		return "", fmt.Errorf("task: no parent loop in context (task skill requires subagent.Spawn wiring)")
	}
	// Adapter: take from parent loop. Exposed via
	// agent.Loop.Adapter? Not yet. We read it indirectly by
	// re-using the parent's Stream/NonStreaming: pass the
	// parent's own "stream source" through. v1.0 takes a
	// simpler route — task skill receives the adapter at
	// construction time. (See installSubagents in root.go.)

	res, err := subagent.Spawn(ctx, s.adapter, parentLoop, cfg, a.Prompt)
	if err != nil {
		// Spawn returned a (Summary, Err) pair where the
		// summary is human-readable. Return it as the tool
		// result so the parent LLM can see what went wrong.
		// The error is also returned for logging.
		return res.Summary, err
	}
	return res.Summary, nil
}
