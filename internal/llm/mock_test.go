package llm

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestMock_NonStreaming_NoTool(t *testing.T) {
	a := NewMockAdapter("mock", nil)
	calls, content, err := a.NonStreaming(context.Background(), []Message{
		{Role: "user", Content: "hello"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Errorf("expected no tool_calls, got %d", len(calls))
	}
	if !strings.Contains(content, "mock response") {
		t.Errorf("content=%q should mention mock response", content)
	}
}

func TestMock_NonStreaming_WithTool(t *testing.T) {
	a := NewMockAdapter("mock", nil)
	calls, _, err := a.NonStreaming(context.Background(), []Message{
		{Role: "user", Content: "please use the tool"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 tool_call, got %d", len(calls))
	}
	if calls[0].Function.Name != "shell" {
		t.Errorf("name=%q", calls[0].Function.Name)
	}
	if calls[0].Function.Arguments != `{"command":"echo hello"}` {
		t.Errorf("args=%q", calls[0].Function.Arguments)
	}
}

func TestMock_NonStreaming_AfterToolResult(t *testing.T) {
	a := NewMockAdapter("mock", nil)
	// Second-turn message: has role=tool.
	_, content, err := a.NonStreaming(context.Background(), []Message{
		{Role: "user", Content: "use the tool"},
		{Role: "tool", ToolCallID: "x", Content: "result-of-tool"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "executed") {
		t.Errorf("after-tool content=%q should mention execution", content)
	}
}

func TestMock_Stream_CancelRespected(t *testing.T) {
	a := NewMockAdapter("mock", nil)
	ctx, cancel := context.WithCancel(context.Background())
	ch, cancelStream, err := a.Stream(ctx, []Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelStream()

	// Drain a few chunks to confirm stream is alive.
	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatal("stream closed before cancel")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("no chunk within 500ms")
	}

	// Cancel and assert channel closes within 200ms.
	cancel()
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return // success
			}
		case <-deadline:
			t.Fatal("stream did not close within 200ms of cancel")
		}
	}
}

// TestMock_Stream_TextBeforeToolCall verifies the mock's chunk ordering
// matches real OpenAI behavior: text content chunks come BEFORE the
// tool_calls chunk in the same stream.
func TestMock_Stream_TextBeforeToolCall(t *testing.T) {
	a := NewMockAdapter("mock", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// "please use the tool" triggers the mock's tool-call branch.
	ch, cancelStream, err := a.Stream(ctx, []Message{
		{Role: "user", Content: "please use the tool"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelStream()

	sawText := false
	var toolCallChunk *Chunk
	for chunk := range ch {
		if chunk.Content != "" {
			sawText = true
		}
		if len(chunk.ToolCalls) > 0 {
			if !sawText {
				t.Errorf("got tool_calls chunk before any text content chunk")
			}
			cc := chunk
			toolCallChunk = &cc
		}
	}
	if toolCallChunk == nil {
		t.Fatal("expected a tool_calls chunk in the stream")
	}
	if !sawText {
		t.Error("expected at least one text content chunk before the tool_calls chunk")
	}
}
