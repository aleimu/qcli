package llm

// ToolDefinition is the OpenAI function-calling schema for a Skill.
// It is registered with the LLM so the model knows what tools are available.
//
// Use NewFunctionTool to construct one — that single entry point keeps the
// wire format (type="function", nested function.{name,description,parameters})
// consistent across every site. Defining the struct inline (with the
// anonymous nested struct literal) is intentionally awkward to discourage.
type ToolDefinition struct {
	Type     string `json:"type"`
	Function struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Parameters  any    `json:"parameters"`
	} `json:"function"`
}

// NewFunctionTool builds a ToolDefinition of type "function" with the
// given name, description, and JSON-schema parameters (typically a
// map[string]any describing "type":"object" and its "properties").
//
// This is the canonical constructor — call sites should not need to
// repeat the nested struct literal. PR2 of doc/PLAN.md introduces this
// helper specifically to eliminate seven copy-pasted literals.
func NewFunctionTool(name, description string, parameters any) ToolDefinition {
	var td ToolDefinition
	td.Type = "function"
	td.Function.Name = name
	td.Function.Description = description
	td.Function.Parameters = parameters
	return td
}

// ToolCall represents a tool invocation requested by the LLM.
//
// Wire format (OpenAI function calling, also what MiniMax expects in the
// assistant message's `tool_calls` array):
//
//	{"id":"call_xxx","type":"function","function":{"name":"shell","arguments":"{...}"}}
//
// The nested `function` object is required — sending a flat
// `{id,name,arguments}` object causes MiniMax to reject the second turn
// with "invalid function arguments json string" / "unknown error (1000)".
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type,omitempty"` // always "function" when present
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // stringified JSON object
	} `json:"function"`
}

// ToolName returns the tool name (convenience accessor).
func (t ToolCall) ToolName() string { return t.Function.Name }

// Arguments returns the stringified JSON arguments (convenience accessor).
func (t ToolCall) Arguments() string { return t.Function.Arguments }

// SetArguments sets the stringified JSON arguments.
func (t *ToolCall) SetArguments(args string) { t.Function.Arguments = args }

// ToolResult is the result of a tool execution, fed back to the LLM.
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Output    string `json:"output"`
}

// Message represents a chat message.
// For role=tool messages, use ToolCallID per OpenAI/MiniMax API spec.
// For role=assistant messages that include tool calls, include both Content and ToolCalls.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCallID string     `json:"tool_call_id,omitempty"` // for role=tool messages
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`   // for role=assistant messages with tool calls
}

// Chunk represents a streaming response fragment.
type Chunk struct {
	Content      string       `json:"content"`
	FinishReason string       `json:"finish_reason"`
	ToolCalls    []ToolCall   `json:"tool_calls,omitempty"`
}
