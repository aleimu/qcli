package agent

import (
	"context"
	"testing"

	"github.com/example/qcli/internal/llm"
)

// TestLoop_SetSystemMessages_PrependedToLLMCall verifies that the
// system messages passed to SetSystemMessages reach the LLM as
// prepended system-role messages. This is the integration point
// between internal/prompt and internal/agent: if it breaks, the
// user-edited prompts/*.md files stop influencing the model.
//
// We use a capturingAdapter that snapshots whatever the loop sends.
func TestLoop_SetSystemMessages_PrependedToLLMCall(t *testing.T) {
	a := &capturingAdapter{
		scriptAdapter: &scriptAdapter{
			steps: []scriptStep{{content: "hi"}},
		},
	}

	l := NewLoop(a, nil)
	l.SetSystemMessages([]llm.Message{
		{Role: "system", Content: "FIRST"},
		{Role: "system", Content: "SECOND"},
	})

	if _, err := l.RunOnce(context.Background(), "user says hi", Hooks{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	msgs := a.captured
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3 (2 system + 1 user); got: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "system" || msgs[0].Content != "FIRST" {
		t.Errorf("msgs[0]: got %+v, want {system, FIRST}", msgs[0])
	}
	if msgs[1].Role != "system" || msgs[1].Content != "SECOND" {
		t.Errorf("msgs[1]: got %+v, want {system, SECOND}", msgs[1])
	}
	if msgs[2].Role != "user" || msgs[2].Content != "user says hi" {
		t.Errorf("msgs[2]: got %+v, want {user, user says hi}", msgs[2])
	}
}

// TestLoop_NilSystemMessages_FallsBackToBuiltIn ensures the loop
// still works when SetSystemMessages was never called (the legacy
// pre-prompt-loader behavior). The system message should be the
// output of BuildSystemPrompt — non-empty, at least one message.
func TestLoop_NilSystemMessages_FallsBackToBuiltIn(t *testing.T) {
	a := &capturingAdapter{
		scriptAdapter: &scriptAdapter{
			steps: []scriptStep{{content: "ok"}},
		},
	}

	l := NewLoop(a, nil)
	// No SetSystemMessages call.

	if _, err := l.RunOnce(context.Background(), "ping", Hooks{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	msgs := a.captured
	if len(msgs) < 2 {
		t.Fatalf("expected at least system+user, got %d messages", len(msgs))
	}
	if msgs[0].Role != "system" {
		t.Errorf("first message role: got %q, want system", msgs[0].Role)
	}
	if msgs[0].Content == "" {
		t.Errorf("system content should not be empty (BuildSystemPrompt default)")
	}
}

// TestLoop_SetSystemMessages_ReplacesPriorBundle verifies that
// calling SetSystemMessages twice replaces the bundle (does not
// append or merge). Important so a -reload-prompts style command
// works without accumulating fragments.
func TestLoop_SetSystemMessages_ReplacesPriorBundle(t *testing.T) {
	a := &capturingAdapter{
		scriptAdapter: &scriptAdapter{
			steps: []scriptStep{{content: "ok"}},
		},
	}

	l := NewLoop(a, nil)
	l.SetSystemMessages([]llm.Message{{Role: "system", Content: "OLD"}})
	l.SetSystemMessages([]llm.Message{{Role: "system", Content: "NEW"}})

	if _, err := l.RunOnce(context.Background(), "ping", Hooks{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	msgs := a.captured
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
	if msgs[0].Content != "NEW" {
		t.Errorf("expected NEW, got %q (OLD leaked through?)", msgs[0].Content)
	}
	for _, m := range msgs {
		if m.Content == "OLD" {
			t.Errorf("OLD system message still present; SetSystemMessages should replace, not append")
		}
	}
}

// capturingAdapter wraps a scriptAdapter and records the message
// slice the loop sends. The wrapped methods (NonStreaming, Stream)
// shadow the embedded scriptAdapter methods so we observe first
// and then delegate.
type capturingAdapter struct {
	*scriptAdapter
	captured []llm.Message
}

func (c *capturingAdapter) NonStreaming(ctx context.Context, messages []llm.Message, schemas []llm.ToolDefinition) ([]llm.ToolCall, string, error) {
	// Deep-copy so subsequent mutations by the loop don't change
	// what we observe.
	captured := make([]llm.Message, len(messages))
	copy(captured, messages)
	c.captured = captured
	return c.scriptAdapter.NonStreaming(ctx, messages, schemas)
}

func (c *capturingAdapter) Stream(ctx context.Context, messages []llm.Message, schemas []llm.ToolDefinition) (<-chan llm.Chunk, context.CancelFunc, error) {
	captured := make([]llm.Message, len(messages))
	copy(captured, messages)
	c.captured = captured
	return c.scriptAdapter.Stream(ctx, messages, schemas)
}
