package shell

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"runtime"
	"strings"

	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/skill/policy"
)

// Skill implements shell command execution.
type Skill struct{}

// New creates a new shell skill.
func New() *Skill { return &Skill{} }

// Name returns the skill name.
func (s *Skill) Name() string { return "shell" }

// Description returns the description with OS context.
func (s *Skill) Description() string {
	shell, _ := getShell()
	return fmt.Sprintf("Execute a shell command (%s) and return stdout+stderr combined output.", shell)
}

// InputSchema defines the expected input.
var InputSchema = `{
	"type": "object",
	"properties": {
		"command": {"type": "string", "description": "The shell command to execute"}
	},
	"required": ["command"]
}`

// Execute runs a shell command.
func (s *Skill) Execute(ctx context.Context, input string) (string, error) {
	cmd, err := parseInput(input)
	if err != nil {
		return "", err
	}
	if cmd == "" {
		return "", fmt.Errorf("empty command")
	}

	shell, shellArgs := getShell()
	// Use CommandContext so the parent ctx (cancelled by ESC) kills
	// the child process and any grandchildren.
	execCmd := exec.CommandContext(ctx, shell, append(shellArgs, cmd)...)
	// Lock the working directory if the policy set one. This prevents
	// the model from doing `cd / && rm -rf ...` style escapes.
	if base := policy.Global().BaseDir; base != "" {
		execCmd.Dir = base
	}
	output, err := execCmd.CombinedOutput()
	if err != nil {
		return string(output), err
	}
	return string(output), nil
}

// parseInput extracts the "command" field from JSON input.
func parseInput(input string) (string, error) {
	var args map[string]string
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return "", fmt.Errorf("invalid JSON input: %w (raw: %q)", err, truncate(input, 200))
	}
	cmd, ok := args["command"]
	if !ok {
		return "", fmt.Errorf("missing required field: 'command'")
	}
	return strings.TrimSpace(cmd), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// getShell returns the appropriate shell for the OS.
func getShell() (string, []string) {
	switch runtime.GOOS {
	case "windows":
		return "powershell", []string{"-NoProfile", "-Command"}
	default:
		return "/bin/bash", []string{"-c"}
	}
}

// ToolSchema returns the OpenAI function-calling schema for the shell skill.
func (s *Skill) ToolSchema() llm.ToolDefinition {
	shell, _ := getShell()
	return llm.ToolDefinition{
		Type: "function",
		Function: struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Parameters  any    `json:"parameters"`
		}{
			Name:        "shell",
			Description: fmt.Sprintf("Execute a shell command on the local system. Use the %s syntax appropriate for the current OS.", shell),
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "The shell command to execute",
					},
				},
				"required": []string{"command"},
			},
		},
	}
}

// BuildInput creates JSON input from a command.
func BuildInput(command string) string {
	input := map[string]string{"command": command}
	b, _ := json.Marshal(input)
	return string(b)
}
