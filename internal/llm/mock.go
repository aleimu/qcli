package llm

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/example/qcli/internal/logging"
)

// MockAdapter produces canned streaming responses for testing.
type MockAdapter struct {
	NameVal string
	logger  *logging.Logger
	callCnt int32
}

// NewMockAdapter creates a MockAdapter with a given name.
func NewMockAdapter(name string, logger *logging.Logger) *MockAdapter {
	return &MockAdapter{NameVal: name, logger: logger}
}

func (a *MockAdapter) Name() string { return a.NameVal }

func (a *MockAdapter) nextCallNum() int {
	return int(atomic.AddInt32(&a.callCnt, 1))
}

// Stream simulates a streaming response.
// Sends text synchronously in one shot per tick to avoid timing issues,
// but yields to the channel in small batches to simulate streaming.
func (a *MockAdapter) Stream(ctx context.Context, messages []Message, tools []ToolDefinition) (<-chan Chunk, context.CancelFunc, error) {
	callNum := a.nextCallNum()

	ch := make(chan Chunk, 100)
	cancelCtx, cancel := context.WithCancel(ctx)

	go func() {
		defer close(ch)

		// Detect if this is a continuation (tool result present)
		hasToolResult := false
		lastUserMsg := ""
		for _, m := range messages {
			if m.Role == "tool" {
				hasToolResult = true
			}
			if m.Role == "user" {
				lastUserMsg = m.Content
			}
		}

		shouldCallTool := !hasToolResult && strings.Contains(strings.ToLower(lastUserMsg), "tool")

		resp := "This is a mock response from " + a.NameVal + ". How can I help you?"
		if shouldCallTool {
			resp = "Sure, I will execute the shell command for you."
		}
		if hasToolResult {
			resp = "The shell command has been executed. Here is the result:\n" + resp
		}

		prefix := fmt.Sprintf("[#%d] ", callNum)
		if hasToolResult {
			prefix = fmt.Sprintf("[#%d-cont] ", callNum)
		}
		fullResp := prefix + resp

		// Send text in small batches (5 words at a time with small delay)
		// to properly simulate streaming while ensuring cancel is respected.
		words := strings.Split(fullResp, " ")
		for batchStart := 0; batchStart < len(words); batchStart += 5 {
			batchEnd := batchStart + 5
			if batchEnd > len(words) {
				batchEnd = len(words)
			}
			for i := batchStart; i < batchEnd; i++ {
				word := words[i]
				if i > 0 {
					word = " " + word
				}
				chunk := Chunk{Content: word}
				select {
				case ch <- chunk:
				case <-cancelCtx.Done():
					return
				}
			}
			// Yield to give the receiver a chance to process and to respect cancel
			select {
			case <-time.After(5 * time.Millisecond):
			case <-cancelCtx.Done():
				return
			}
		}

		if shouldCallTool {
			tc := ToolCall{
				ID:   fmt.Sprintf("call_mock_%d_001", callNum),
				Type: "function",
			}
			tc.Function.Name = "shell"
			tc.Function.Arguments = `{"command":"echo hello"}`
			// Tool call chunk is sent LAST (after the model has finished
			// streaming any text) to match real OpenAI ordering.
			defer func() {
				select {
				case ch <- Chunk{FinishReason: "tool_calls", ToolCalls: []ToolCall{tc}}:
				case <-cancelCtx.Done():
				}
			}()
		} else {
			defer func() {
				select {
				case ch <- Chunk{FinishReason: "stop"}:
				case <-cancelCtx.Done():
				}
			}()
		}
	}()

	return ch, cancel, nil
}

// NonStreaming returns a canned response with a tool call for testing.
func (a *MockAdapter) NonStreaming(ctx context.Context, messages []Message, tools []ToolDefinition) ([]ToolCall, string, error) {
	callNum := a.nextCallNum()

	hasToolResult := false
	lastUserMsg := ""
	for _, m := range messages {
		if m.Role == "tool" {
			hasToolResult = true
		}
		if m.Role == "user" {
			lastUserMsg = m.Content
		}
	}

	shouldCallTool := !hasToolResult && strings.Contains(strings.ToLower(lastUserMsg), "tool")

	resp := "This is a mock response from " + a.NameVal + ". How can I help you?"
	if shouldCallTool {
		resp = "Sure, I will execute the shell command for you."
	}
	if hasToolResult {
		resp = "The shell command has been executed. Here is the result:\n" + resp
	}

	if shouldCallTool {
		tc := ToolCall{
			ID:   fmt.Sprintf("call_mock_%d_001", callNum),
			Type: "function",
		}
		tc.Function.Name = "shell"
		tc.Function.Arguments = `{"command":"echo hello"}`
		return []ToolCall{tc}, resp, nil
	}
	return nil, resp, nil
}
