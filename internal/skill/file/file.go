package file

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/skill/policy"
)

// Skill implements file operations.
type Skill struct{}

// New creates a new file skill.
func New() *Skill { return &Skill{} }

// Name returns the skill name.
func (s *Skill) Name() string { return "file" }

// Description returns the description with filesystem context.
func (s *Skill) Description() string {
	return "Read or write files on the local filesystem. Use 'read' to get file contents, 'write' to create or overwrite files. Paths are slash-separated and relative to the current working directory."
}

// InputSchema defines the expected input.
var InputSchema = `{
	"type": "object",
	"properties": {
		"operation": {"type": "string", "enum": ["read", "write"]},
		"path": {"type": "string"},
		"content": {"type": "string"}
	},
	"required": ["operation", "path"]
}`

// Execute performs file operations.
func (s *Skill) Execute(ctx context.Context, input string) (string, error) {
	var args struct {
		Operation string `json:"operation"`
		Path      string `json:"path"`
		Content   string `json:"content,omitempty"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return "", fmt.Errorf("invalid JSON input: %w (raw: %q)", err, truncateInput(input, 200))
	}

	if args.Operation == "" {
		return "", fmt.Errorf("missing required field: 'operation' (need 'read' or 'write')")
	}
	if args.Path == "" {
		return "", fmt.Errorf("missing required field: 'path'")
	}

	// Normalize path separators for Windows
	path := filepath.FromSlash(args.Path)

	switch args.Operation {
	case "read":
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return string(data), nil

	case "write":
		if args.Content == "" {
			return "", nil
		}
		// Sandbox check: resolve to absolute path, then ask policy.
		absPath, err := policy.Global().Resolve(path)
		if err != nil {
			return "", fmt.Errorf("resolve path: %w", err)
		}
		if err := policy.Global().CanWrite(absPath); err != nil {
			return "", err
		}
		// Ensure parent directory exists
		dir := filepath.Dir(absPath)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", err
		}
		err = os.WriteFile(absPath, []byte(args.Content), 0644)
		if err != nil {
			return "", err
		}
		return "File written successfully", nil

	default:
		return "", fmt.Errorf("unknown operation %q (want 'read' or 'write')", args.Operation)
	}
}

// ToolSchema returns the OpenAI function-calling schema for the file skill.
func (s *Skill) ToolSchema() llm.ToolDefinition {
	return llm.ToolDefinition{
		Type: "function",
		Function: struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Parameters  any    `json:"parameters"`
		}{
			Name:        "file",
			Description: "Read or write files on the local filesystem. Use slash-separated paths relative to the current working directory.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"operation": map[string]any{
						"type":        "string",
						"description": "The file operation: 'read' (get contents) or 'write' (create/overwrite)",
						"enum":        []string{"read", "write"},
					},
					"path": map[string]any{
						"type":        "string",
						"description": "File path (absolute or relative to current directory)",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "File content to write (required for 'write' operation)",
					},
				},
				"required": []string{"operation", "path"},
			},
		},
	}
}

// ParseInput parses JSON input.
func ParseInput(input string) (*Input, error) {
	var inp Input
	err := json.Unmarshal([]byte(input), &inp)
	return &inp, err
}

// Input represents file operation input.
type Input struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
	Content   string `json:"content,omitempty"`
}

// truncateInput truncates input for error messages, avoiding massive logs.
func truncateInput(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
