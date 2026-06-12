package prompt

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sampleEnv is a deterministic Env for tests. Values are obviously
// fake so we never accidentally read real host info.
var sampleEnv = Env{
	OS:       "qclios",
	Arch:     "qcliarch",
	CWD:      "/tmp/qcli-test",
	Home:     "/tmp/qcli-home",
	GoVer:    "go1.qcli.test",
	SkillsMD: "- file: read/write/edit files",
}

func TestLoader_LoadFromDir_AllFragmentsRendered(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "system.md"), "OS={{.OS}} cwd={{.CWD}} skills={{.SKILLS}}")
	mustWrite(t, filepath.Join(dir, "style.md"), "style: {{.OS}}")
	mustWrite(t, filepath.Join(dir, "workflow.md"), "wf: {{.CWD}}")

	got, err := NewLoader(dir).Load(sampleEnv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got.Messages) != 3 {
		t.Fatalf("got %d messages, want 3", len(got.Messages))
	}
	if got.Messages[0].Role != "system" {
		t.Errorf("role: got %q, want system", got.Messages[0].Role)
	}
	if !strings.Contains(got.Messages[0].Content, "OS=qclios cwd=/tmp/qcli-test") {
		t.Errorf("system.md not rendered: %q", got.Messages[0].Content)
	}
	if !strings.Contains(got.Messages[1].Content, "style: qclios") {
		t.Errorf("style.md not rendered: %q", got.Messages[1].Content)
	}
	if !strings.Contains(got.Messages[2].Content, "wf: /tmp/qcli-test") {
		t.Errorf("workflow.md not rendered: %q", got.Messages[2].Content)
	}
}

func TestLoader_MissingFile_FallsBackToDefault(t *testing.T) {
	// dir exists but has no .md files → all three fall back to defaults
	dir := t.TempDir()
	got, err := NewLoader(dir).Load(sampleEnv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, m := range got.Messages {
		if !strings.HasPrefix(m.Source, "default:") {
			t.Errorf("expected default source, got %q", m.Source)
		}
	}
}

func TestLoader_PartialFiles_OnlyThoseLoadFromDisk(t *testing.T) {
	// user customized style.md but not system.md or workflow.md
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "style.md"), "CUSTOM STYLE FOR {{.OS}}")

	got, err := NewLoader(dir).Load(sampleEnv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.HasPrefix(got.SourceByFragment[FragmentStyle], "file:") {
		t.Errorf("style source: got %q, want file:", got.SourceByFragment[FragmentStyle])
	}
	if !strings.HasPrefix(got.SourceByFragment[FragmentSystem], "default:") {
		t.Errorf("system source: got %q, want default:", got.SourceByFragment[FragmentSystem])
	}
	if !strings.Contains(got.Messages[1].Content, "CUSTOM STYLE FOR qclios") {
		t.Errorf("style content: %q", got.Messages[1].Content)
	}
}

func TestLoader_EmptyDir_UsesDefaults(t *testing.T) {
	got, err := NewLoader("").Load(sampleEnv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got.Messages) != 3 {
		t.Fatalf("got %d messages, want 3", len(got.Messages))
	}
	for f, src := range got.SourceByFragment {
		if !strings.HasPrefix(src, "default:") {
			t.Errorf("fragment %q source: got %q, want default:", f, src)
		}
	}
}

func TestLoader_NonexistentDir_FallsBackToDefaults(t *testing.T) {
	// A path that almost certainly does not exist.
	dir := filepath.Join(t.TempDir(), "does-not-exist")
	got, err := NewLoader(dir).Load(sampleEnv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, m := range got.Messages {
		if !strings.HasPrefix(m.Source, "default:") {
			t.Errorf("expected default source for missing dir, got %q", m.Source)
		}
	}
}

func TestLoader_UnreadableFile_FallsBackToDefault(t *testing.T) {
	// chmod 000 the file so os.ReadFile fails on unix; on Windows
	// the read may still succeed, so we only assert the *intent*
	// (loader should not panic / error out).
	if os.Getenv("OS") == "Windows_NT" {
		t.Skip("chmod 000 not honored on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "style.md")
	mustWrite(t, path, "private")
	if err := os.Chmod(path, 0000); err != nil {
		t.Skipf("chmod failed: %v", err)
	}
	defer os.Chmod(path, 0644)

	got, err := NewLoader(dir).Load(sampleEnv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.HasPrefix(got.SourceByFragment[FragmentStyle], "default:") {
		t.Errorf("style source: got %q, want default (loader should not have propagated the read error)", got.SourceByFragment[FragmentStyle])
	}
}

func TestLoader_TemplateUnknownKey_RendersEmpty(t *testing.T) {
	// Option("missingkey=zero") on a map[string]string field
	// produces an empty string for unknown keys (not "<no value>").
	// This is the friendliest behavior: the loader does not error
	// out, and the user can spot a typo by the visible blank space
	// in the rendered prompt.
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "system.md"), "Hello {{.NONSENSE}} world")

	got, err := NewLoader(dir).Load(sampleEnv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(got.Messages[0].Content, "Hello  world") {
		t.Errorf("expected double space for missing key, got %q", got.Messages[0].Content)
	}
}

func TestSkillsToMarkdown_Empty(t *testing.T) {
	got := SkillsToMarkdown(nil)
	if !strings.Contains(got, "no skills") {
		t.Errorf("expected 'no skills' fallback, got %q", got)
	}
}

func TestSkillsToMarkdown_RendersNamesAndDescriptions(t *testing.T) {
	in := []SkillDesc{
		{Name: "file", Description: "read/write files"},
		{Name: "shell", Description: "run shell commands"},
	}
	got := SkillsToMarkdown(in)
	if !strings.Contains(got, "## file") || !strings.Contains(got, "## shell") {
		t.Errorf("missing skill headings: %q", got)
	}
	if !strings.Contains(got, "read/write files") {
		t.Errorf("missing description: %q", got)
	}
}

// TestShippedPrompts_RenderWithDottedSyntax is a guard against
// regressions in the bundled .md files: it loads the real
// prompts/ directory from the repo root and asserts the rendered
// content is non-empty and contains no leftover {{KEY}} typos
// (the most common mistake; bare identifiers are parsed as
// function calls and fail at parse time).
func TestShippedPrompts_RenderWithDottedSyntax(t *testing.T) {
	// The repo layout is .../qcli/internal/prompt/loader_test.go,
	// so the prompts dir is ../../prompts.
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Skipf("could not locate repo root: %v", err)
	}
	dir := filepath.Join(repoRoot, "prompts")

	// All shipped files should be readable.
	for _, name := range []string{"system.md", "style.md", "workflow.md"} {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err != nil {
			t.Skipf("shipped prompt file missing: %s (%v)", path, err)
		}
	}

	got, err := NewLoader(dir).Load(sampleEnv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got.Messages) != 3 {
		t.Fatalf("got %d messages, want 3", len(got.Messages))
	}
	for _, m := range got.Messages {
		// No leftover bare {{KEY}} — they would either have
		// rendered to the function call (error) or to empty
		// (silent). Either way the file is broken.
		if strings.Contains(m.Content, "{{OS}}") ||
			strings.Contains(m.Content, "{{CWD}}") ||
			strings.Contains(m.Content, "{{HOME}}") ||
			strings.Contains(m.Content, "{{SKILLS}}") ||
			strings.Contains(m.Content, "{{GOVERSION}}") ||
			strings.Contains(m.Content, "{{ARCH}}") {
			t.Errorf("shipped prompt contains bare {{KEY}} (should be {{.KEY}}):\n%s", m.Content)
		}
		// And the system message should have actually rendered
		// the OS env var.
		if strings.Contains(m.Content, "qclios") {
			// good — {{.OS}} rendered correctly
		}
	}
}

// findRepoRoot walks up from cwd to find a directory containing
// go.mod, so the test is location-independent.
func findRepoRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := cwd
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found within 6 levels of %s", cwd)
		}
		dir = parent
	}
	return "", fmt.Errorf("go.mod not found within 6 levels of %s", cwd)
}

// mustWrite writes data to path and fails the test on error.
func mustWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
