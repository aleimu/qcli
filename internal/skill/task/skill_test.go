// Tests for the task skill. The skill is a thin wrapper over
// the subagent package; these tests focus on:
//
//   - Preset resolution (known vs. unknown)
//   - Default preset selection when the LLM omits "agent"
//   - The "missing required field" path
//   - The header format of the returned summary
//
// The full Spawn contract (depth-limit, cancel, isolation) is
// covered by subagent_test.go — we do not duplicate it here.
package task

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/agent/subagent"
	"github.com/example/qcli/internal/llm"
)

// stubAdapter implements llm.Adapter. The task skill does not
// call the adapter directly (subagent.Spawn does) but we need
// one to satisfy taskskill.New(presets, defaultName, adapter).
type stubAdapter struct {
	name    string
	calls   int32
	content string
}

func (a *stubAdapter) Name() string { return a.name }

func (a *stubAdapter) NonStreaming(_ context.Context, _ []llm.Message, _ []llm.ToolDefinition) ([]llm.ToolCall, string, error) {
	atomic.AddInt32(&a.calls, 1)
	return nil, a.content, nil
}

func (a *stubAdapter) Stream(_ context.Context, _ []llm.Message, _ []llm.ToolDefinition) (<-chan llm.Chunk, context.CancelFunc, error) {
	ch := make(chan llm.Chunk)
	close(ch)
	return ch, func() {}, nil
}

// fakeParent builds a parent loop wired to a stub adapter. The
// loop's memory manager is non-nil so subagent.Spawn's memory
// wiring path runs (no LLM calls are made because the child
// loop's adapter is the SAME stub, but with a canned content
// response).
func fakeParent(t *testing.T) *agent.Loop {
	t.Helper()
	adp := &stubAdapter{name: "test", content: "stub child response"}
	return agent.NewLoop(adp, nil)
}

// samplePresets returns a small preset table for tests.
func samplePresets() Presets {
	return Presets{
		"researcher": {
			Name:         "researcher",
			SystemPrompt: "you are a researcher",
			MaxTurns:     5,
		},
		"coder": {
			Name:         "coder",
			SystemPrompt: "you are a coder",
			MaxTurns:     8,
		},
	}
}

// wrapWithLoop simulates what subagent.Spawn does in production:
// the parent loop is stashed in ctx under WithLoop. Without
// this, the task skill cannot find the parent loop and the
// test will hit the "no parent loop" guard.
func wrapWithLoop(parent *agent.Loop) context.Context {
	return subagent.WithLoop(context.Background(), parent)
}

// ----------------------------------------------------------------
// 1. Known preset → subagent runs, summary returned
// ----------------------------------------------------------------

func TestTaskSkill_KnownPreset_Dispatches(t *testing.T) {
	// The task skill's adapter is a separate stub that the
	// CHILD loop will use. We arrange for it to return a
	// canned "child answer" so the test does not depend on a
	// real LLM.
	childAdapter := &stubAdapter{name: "child", content: "child answer here"}
	s := New(samplePresets(), "researcher", childAdapter)

	parent := fakeParent(t)
	ctx := wrapWithLoop(parent)

	out, err := s.Execute(ctx, `{"agent":"researcher","prompt":"list the TODOs"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "child answer here") {
		t.Errorf("output = %q, want it to contain 'child answer here'", out)
	}
	if !strings.Contains(out, "[SubAgent") {
		t.Errorf("output = %q, want '[SubAgent' header from subagent.Spawn", out)
	}
	// The CHILD adapter was called once (the parent adapter
	// is not used by the task skill's child loop).
	if got := atomic.LoadInt32(&childAdapter.calls); got != 1 {
		t.Errorf("child adapter calls = %d, want 1", got)
	}
}

// ----------------------------------------------------------------
// 2. Unknown preset → clear error listing known names
// ----------------------------------------------------------------

func TestTaskSkill_UnknownPreset_ClearError(t *testing.T) {
	s := New(samplePresets(), "researcher", &stubAdapter{name: "x"})
	parent := fakeParent(t)
	ctx := wrapWithLoop(parent)

	out, err := s.Execute(ctx, `{"agent":"wizard","prompt":"..."}`)
	if err == nil {
		t.Fatalf("expected error for unknown preset, got nil (out=%q)", out)
	}
	if !strings.Contains(err.Error(), "wizard") {
		t.Errorf("error = %q, want it to mention 'wizard'", err.Error())
	}
	if !strings.Contains(err.Error(), "researcher") {
		t.Errorf("error = %q, want it to list 'researcher' as a known preset", err.Error())
	}
	if !strings.Contains(err.Error(), "coder") {
		t.Errorf("error = %q, want it to list 'coder' as a known preset", err.Error())
	}
}

// ----------------------------------------------------------------
// 3. Default preset is used when LLM omits "agent"
// ----------------------------------------------------------------

func TestTaskSkill_DefaultPresetUsedWhenAgentOmitted(t *testing.T) {
	childAdapter := &stubAdapter{name: "child", content: "default preset answer"}
	s := New(samplePresets(), "researcher", childAdapter)
	parent := fakeParent(t)
	ctx := wrapWithLoop(parent)

	// Note: no "agent" field in the input.
	out, err := s.Execute(ctx, `{"prompt":"do the thing"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "default preset answer") {
		t.Errorf("output = %q, want it to contain 'default preset answer'", out)
	}
	if !strings.Contains(out, "'researcher'") {
		t.Errorf("output = %q, want header to mention 'researcher' (the default)", out)
	}
}

// ----------------------------------------------------------------
// 4. Empty prompt is rejected
// ----------------------------------------------------------------

func TestTaskSkill_EmptyPrompt_Rejected(t *testing.T) {
	s := New(samplePresets(), "researcher", &stubAdapter{})
	parent := fakeParent(t)
	ctx := wrapWithLoop(parent)

	_, err := s.Execute(ctx, `{"prompt":""}`)
	if err == nil {
		t.Error("empty prompt: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "prompt") {
		t.Errorf("error = %q, want mention of 'prompt'", err.Error())
	}
}

// ----------------------------------------------------------------
// 5. Missing "agent" AND no default configured → error
// ----------------------------------------------------------------

func TestTaskSkill_MissingAgentNoDefault_Errors(t *testing.T) {
	// defaultName = "" simulates a misconfigured install.
	s := New(samplePresets(), "", &stubAdapter{})
	parent := fakeParent(t)
	ctx := wrapWithLoop(parent)

	_, err := s.Execute(ctx, `{"prompt":"do the thing"}`)
	if err == nil {
		t.Error("missing agent + no default: expected error")
	}
}

// ----------------------------------------------------------------
// 6. Invalid JSON is rejected with a clear error
// ----------------------------------------------------------------

func TestTaskSkill_InvalidJSON_Rejected(t *testing.T) {
	s := New(samplePresets(), "researcher", &stubAdapter{})
	parent := fakeParent(t)
	ctx := wrapWithLoop(parent)

	_, err := s.Execute(ctx, `{not json}`)
	if err == nil {
		t.Error("invalid JSON: expected error")
	}
	if !strings.Contains(err.Error(), "JSON") {
		t.Errorf("error = %q, want mention of 'JSON'", err.Error())
	}
}

// ----------------------------------------------------------------
// 7. No parent loop in ctx → clear error (defensive)
// ----------------------------------------------------------------

func TestTaskSkill_NoParentLoopInContext_Errors(t *testing.T) {
	s := New(samplePresets(), "researcher", &stubAdapter{})
	// Note: NO wrapWithLoop — ctx is plain.
	_, err := s.Execute(context.Background(), `{"prompt":"do the thing"}`)
	if err == nil {
		t.Error("missing parent loop in ctx: expected error")
	}
	if !strings.Contains(err.Error(), "parent loop") {
		t.Errorf("error = %q, want mention of 'parent loop'", err.Error())
	}
}

// ----------------------------------------------------------------
// 8. ToolSchema is well-formed (model-visible contract)
// ----------------------------------------------------------------

func TestTaskSkill_ToolSchema(t *testing.T) {
	s := New(samplePresets(), "researcher", &stubAdapter{})
	schema := s.ToolSchema()
	if schema.Function.Name != "task" {
		t.Errorf("schema name = %q, want 'task'", schema.Function.Name)
	}
	if schema.Function.Description == "" {
		t.Error("schema description empty")
	}
	// The schema is a map[string]any. Verify "prompt" is in
	// the required list — that is the contract the LLM sees.
	params, _ := schema.Function.Parameters.(map[string]any)
	if params == nil {
		t.Fatal("schema parameters is not a map")
	}
	required, _ := params["required"].([]string)
	found := false
	for _, r := range required {
		if r == "prompt" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("required list %v does not contain 'prompt'", required)
	}
}
