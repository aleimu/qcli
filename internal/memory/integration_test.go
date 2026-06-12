package memory_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/llm"
	memorypkg "github.com/example/qcli/internal/memory"
	"github.com/example/qcli/internal/skill"
	memskill "github.com/example/qcli/internal/skill/memory"
)

// TestEndToEnd_ToolCallToMemoryPersistence wires the memory skill
// into the global registry, then runs an agent turn that
// exercises:
//
//   1. The model issues a tool_call for memory.remember
//   2. The loop dispatches to the memory skill
//   3. The skill writes to working + project long-term
//   4. On FlushAtShutdown, the JSONL file appears on disk
//   5. A fresh LongTermMemory reloaded from the same file sees
//      the entry (roundtrip)
//
// This is the highest-level contract for PR1: the skill is
// registered, the loop can dispatch to it, the write reaches
// disk, and a subsequent session can read it back.
func TestEndToEnd_ToolCallToMemoryPersistence(t *testing.T) {
	dir := t.TempDir()
	projPath := filepath.Join(dir, "proj.jsonl")

	// 1. Build the Manager (working + project layers).
	working := memorypkg.NewWorkingMemory()
	projLT := memorypkg.NewLongTermMemory(projPath)
	if err := projLT.Load(nil); err != nil {
		t.Fatalf("projLT load: %v", err)
	}
	mgr := memorypkg.NewManager(working, nil, projLT)
	if err := mgr.SeedFromLongTerm(); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 2. Register the memory skill. Unregister first to be
	//    isolated from any other test that may have registered
	//    it (none does, but the pattern is defensive).
	_ = skill.Unregister("memory")
	skill.Register(memskill.New(mgr))
	defer skill.Unregister("memory")

	// 3. Verify the skill is in the registry.
	s, ok := skill.Get("memory")
	if !ok {
		t.Fatal("memory skill not registered")
	}
	if s.Name() != "memory" {
		t.Errorf("skill name: got %q, want memory", s.Name())
	}

	// 4. Use a mock adapter that emits a tool_call for
	//    memory.remember, then on the next call emits a final
	//    assistant message. (The default loop calls
	//    NonStreaming when streaming is off; we leave it off.)
	adapter := &mockMemAdapter{
		tc: llm.ToolCall{
			ID:   "call_1",
			Type: "function",
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{
				Name:      "memory",
				Arguments: `{"operation":"remember","key":"go_indent","value":"tabs","tags":["style"]}`,
			},
		},
	}
	loop := agent.NewLoop(adapter, nil)
	loop.SetMemory(mgr)

	// 5. Run a single turn. The loop should call the skill, get
	//    back a result, then call the LLM again; the mock has
	//    no more tool calls and returns a final message.
	//    (The "go_indent" key is checked in step 7 — the LLM
	//    final text is just the mock's confirmation, the key
	//    shows up in the JSONL file.)
	out, err := loop.RunOnce(context.Background(), "remember go indent convention", agent.Hooks{})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if out == "" {
		t.Error("expected non-empty loop output")
	}

	// 6. Persist long-term.
	if err := mgr.FlushAtShutdown(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	// 7. Verify the JSONL file exists and contains the entry.
	data, err := os.ReadFile(projPath)
	if err != nil {
		t.Fatalf("read proj.jsonl: %v", err)
	}
	if !strings.Contains(string(data), `"go_indent"`) {
		t.Errorf("proj.jsonl missing key: %s", data)
	}
	if !strings.Contains(string(data), `"tabs"`) {
		t.Errorf("proj.jsonl missing value: %s", data)
	}

	// 8. Roundtrip: a fresh LongTermMemory loaded from the same
	//    file should see the entry.
	lt2 := memorypkg.NewLongTermMemory(projPath)
	if err := lt2.Load(nil); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if lt2.Size() != 1 {
		t.Errorf("after reload: size=%d, want 1", lt2.Size())
	}
	e, ok := lt2.Lookup("go_indent")
	if !ok {
		t.Fatal("go_indent missing after reload")
	}
	if e.Value != "tabs" {
		t.Errorf("value after reload: %q, want tabs", e.Value)
	}
}

// mockMemAdapter is a minimal adapter that emits a single
// tool_call on the first call, then a final assistant message on
// the second. We detect "first" vs "second" by scanning the
// history for a role="tool" message, which the loop appends
// after the skill runs.
type mockMemAdapter struct {
	tc llm.ToolCall
}

func (m *mockMemAdapter) Name() string { return "mock-mem" }

func (m *mockMemAdapter) NonStreaming(_ context.Context, messages []llm.Message, _ []llm.ToolDefinition) ([]llm.ToolCall, string, error) {
	for _, msg := range messages {
		if msg.Role == "tool" {
			// Post-tool: return a final text message.
			return nil, "memory written successfully", nil
		}
	}
	return []llm.ToolCall{m.tc}, "", nil
}

func (m *mockMemAdapter) Stream(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) (<-chan llm.Chunk, context.CancelFunc, error) {
	ch := make(chan llm.Chunk, 4)
	hasToolResult := false
	for _, msg := range messages {
		if msg.Role == "tool" {
			hasToolResult = true
			break
		}
	}
	cancel := func() { close(ch) }
	go func() {
		defer close(ch)
		if !hasToolResult {
			ch <- llm.Chunk{
				Content:   "",
				ToolCalls: []llm.ToolCall{m.tc},
			}
			return
		}
		ch <- llm.Chunk{Content: "memory written successfully"}
	}()
	return ch, cancel, nil
}
