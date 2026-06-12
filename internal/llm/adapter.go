package llm

import (
	"context"
)

// Adapter is the interface all LLM backends must implement.
type Adapter interface {
	// Stream yields response chunks and returns an optional error.
	// The cancel func is provided to allow the caller to interrupt the stream.
	// tools may be nil; if non-nil the LLM will be informed of available tools.
	Stream(ctx context.Context, messages []Message, tools []ToolDefinition) (<-chan Chunk, context.CancelFunc, error)
	// NonStreaming makes a blocking call and returns complete tool calls (if any)
	// and content. This avoids SSE race conditions when tool call arguments are
	// still in-flight when tool_calls is detected.
	NonStreaming(ctx context.Context, messages []Message, tools []ToolDefinition) ([]ToolCall, string, error)
	// Name returns the adapter's identifier (e.g. "openai", "anthropic", "mock").
	Name() string
}
