package file

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	return "Read, write, or edit files on the local filesystem. Use 'read' to get file contents, 'write' to create/overwrite, 'edit' to apply an exact-text replacement (Diff-style, token-efficient). Paths are slash-separated and resolved against the sandbox base directory."
}

// InputSchema defines the expected input.
var InputSchema = `{
	"type": "object",
	"properties": {
		"operation":   {"type": "string", "enum": ["read", "write", "edit"]},
		"path":        {"type": "string"},
		"content":     {"type": "string"},
		"search_text": {"type": "string"},
		"new_text":    {"type": "string"},
		"replace_all": {"type": "boolean"}
	},
	"required": ["operation", "path"]
}`

// editArgs is the argument shape for operation="edit". We keep it
// in a separate struct (vs reusing the main args) so missing fields
// produce clear errors like "missing required field: search_text"
// rather than a generic JSON unmarshal failure.
type editArgs struct {
	SearchText string `json:"search_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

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
		return "", fmt.Errorf("missing required field: 'operation' (need 'read', 'write', or 'edit')")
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

	case "edit":
		return s.executeEdit(path, input)

	default:
		return "", fmt.Errorf("unknown operation %q (want 'read', 'write', or 'edit')", args.Operation)
	}
}

// executeEdit implements the Diff-style operation. It re-parses the
// raw input to pick up search_text / new_text / replace_all, which
// are not part of the main args struct. We could decode the JSON
// twice into a single mega-struct but separating concerns here makes
// the read/write paths' validation messages crisper.
func (s *Skill) executeEdit(path, rawInput string) (string, error) {
	var edit editArgs
	if err := json.Unmarshal([]byte(rawInput), &edit); err != nil {
		return "", fmt.Errorf("edit: invalid JSON: %w", err)
	}
	if edit.SearchText == "" {
		return "", fmt.Errorf("edit: missing required field: 'search_text' (the exact text to replace)")
	}
	// new_text may be empty (legitimate "delete this block" use case)
	// so we don't validate it.

	// Sandbox check first -- refuse before reading the file so we
	// don't leak file contents into an error message after a
	// successful read but a failed permission check.
	absPath, err := policy.Global().Resolve(path)
	if err != nil {
		return "", fmt.Errorf("edit: resolve path: %w", err)
	}
	if err := policy.Global().CanWrite(absPath); err != nil {
		return "", fmt.Errorf("edit: %w", err)
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return "", fmt.Errorf("edit: read %s: %w", absPath, err)
	}
	original := string(data)

	// Count matches before replacing so we can report a clear
	// "no match" or "multiple matches" error and so we know
	// whether anything actually changed.
	count := strings.Count(original, edit.SearchText)
	if count == 0 {
		return "", fmt.Errorf("edit: search_text not found in %s; verify the exact whitespace and indentation", filepath.ToSlash(path))
	}
	if count > 1 && !edit.ReplaceAll {
		return "", fmt.Errorf("edit: search_text matches %d locations in %s; pass replace_all=true to replace all, or include more context to make the match unique", count, filepath.ToSlash(path))
	}

	var updated string
	if edit.ReplaceAll {
		updated = strings.ReplaceAll(original, edit.SearchText, edit.NewText)
	} else {
		// count==1 here, so Replace is unambiguous.
		updated = strings.Replace(original, edit.SearchText, edit.NewText, 1)
	}

	if err := os.WriteFile(absPath, []byte(updated), 0644); err != nil {
		return "", fmt.Errorf("edit: write %s: %w", absPath, err)
	}
	if edit.ReplaceAll {
		return fmt.Sprintf("Edited %d occurrence(s) in %s", count, filepath.ToSlash(path)), nil
	}
	return fmt.Sprintf("Edited 1 occurrence in %s", filepath.ToSlash(path)), nil
}

// ToolSchema returns the OpenAI function-calling schema for the file skill.
func (s *Skill) ToolSchema() llm.ToolDefinition {
	return llm.NewFunctionTool(
		"file",
		"Read, write, or edit files on the local filesystem.\n"+
			"- 'read': return file contents. Args: path.\n"+
			"- 'write': create/overwrite a file with content. Args: path, content.\n"+
			"- 'edit': apply a Diff-style exact-text replacement. Args: path, search_text, new_text, replace_all (optional, default false). "+
			"Prefer 'edit' over 'write' for changes to existing files -- it sends only the changed lines and is far more token-efficient.",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"operation": map[string]any{
					"type":        "string",
					"description": "The file operation: 'read' (get contents), 'write' (create/overwrite), or 'edit' (apply exact-text replacement)",
					"enum":        []string{"read", "write", "edit"},
				},
				"path": map[string]any{
					"type":        "string",
					"description": "File path (absolute or relative to current directory)",
				},
				"content": map[string]any{
					"type":        "string",
					"description": "File content to write (required for 'write' operation)",
				},
				"search_text": map[string]any{
					"type":        "string",
					"description": "Exact text to search for (required for 'edit'). Include enough surrounding lines to make the match unique.",
				},
				"new_text": map[string]any{
					"type":        "string",
					"description": "Replacement text (required for 'edit'; may be empty to delete the matched block)",
				},
				"replace_all": map[string]any{
					"type":        "boolean",
					"description": "If true, replace every occurrence of search_text; if false (default), search_text must match exactly one location.",
				},
			},
			"required": []string{"operation", "path"},
		},
	)
}

// ParseInput parses JSON input.
func ParseInput(input string) (*Input, error) {
	var inp Input
	err := json.Unmarshal([]byte(input), &inp)
	return &inp, err
}

// Input represents file operation input.
type Input struct {
	Operation  string `json:"operation"`
	Path       string `json:"path"`
	Content    string `json:"content,omitempty"`
	SearchText string `json:"search_text,omitempty"`
	NewText    string `json:"new_text,omitempty"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

// truncateInput truncates input for error messages, avoiding massive logs.
func truncateInput(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
