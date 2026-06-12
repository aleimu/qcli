package skill

import (
	"context"

	"github.com/example/qcli/internal/llm"
)

// Skill defines the interface for tool skills.
type Skill interface {
	// Name returns the skill name.
	Name() string
	// Description returns a brief description.
	Description() string
	// Execute runs the skill with given input JSON string.
	Execute(ctx context.Context, input string) (string, error)
	// ToolSchema returns the OpenAI function-calling schema for this skill.
	ToolSchema() llm.ToolDefinition
}

// Result represents skill execution result.
type Result struct {
	ToolCallID string
	Name       string
	Output     string
	Error      error
}
