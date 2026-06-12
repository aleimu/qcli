package file

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/example/qcli/internal/skill/policy"
)

// installTempPolicy is a small helper: snapshot the global policy,
// install a permissive one rooted at t.TempDir(), and register a
// cleanup that restores the previous policy. Used by all edit_*
// tests so they don't bleed into each other or into other packages.
func installTempPolicy(t *testing.T) string {
	t.Helper()
	saved := policy.Global()
	dir := t.TempDir()
	policy.SetGlobal(&policy.PathPolicy{BaseDir: dir})
	t.Cleanup(func() { policy.SetGlobal(saved) })
	return dir
}

func TestExecute_Edit_Success(t *testing.T) {
	dir := installTempPolicy(t)
	target := filepath.Join(dir, "greet.txt")
	if err := os.WriteFile(target, []byte("hello world\nfoo bar\nbaz\n"), 0644); err != nil {
		t.Fatal(err)
	}

	s := &Skill{}
	in := `{"operation":"edit","path":"` + filepath.ToSlash(target) +
		`","search_text":"foo bar","new_text":"FOO BAR"}`
	out, err := s.Execute(context.Background(), in)
	if err != nil {
		t.Fatalf("edit: %v (out=%q)", err, out)
	}
	if !strings.Contains(out, "Edited 1") {
		t.Errorf("expected 'Edited 1' in result, got %q", out)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world\nFOO BAR\nbaz\n" {
		t.Errorf("file content wrong: %q", got)
	}
}

func TestExecute_Edit_EmptyNewText_DeletesBlock(t *testing.T) {
	// A legitimate use case: remove a block of code. new_text is
	// intentionally empty.
	dir := installTempPolicy(t)
	target := filepath.Join(dir, "code.go")
	original := "package x\n\n// deprecated\nfunc Old() {}\n\nfunc New() {}\n"
	if err := os.WriteFile(target, []byte(original), 0644); err != nil {
		t.Fatal(err)
	}

	s := &Skill{}
	in := `{"operation":"edit","path":"` + filepath.ToSlash(target) +
		`","search_text":"// deprecated\nfunc Old() {}\n\n","new_text":""}`
	out, err := s.Execute(context.Background(), in)
	if err != nil {
		t.Fatalf("edit: %v (out=%q)", err, out)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "package x\n\nfunc New() {}\n" {
		t.Errorf("file content wrong: %q", got)
	}
}

func TestExecute_Edit_NoMatch_Errors(t *testing.T) {
	dir := installTempPolicy(t)
	target := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(target, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}

	s := &Skill{}
	in := `{"operation":"edit","path":"` + filepath.ToSlash(target) +
		`","search_text":"nope","new_text":"x"}`
	out, err := s.Execute(context.Background(), in)
	if err == nil {
		t.Fatalf("expected error for missing search_text, got out=%q", out)
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("expected 'not found' in error, got: %v", err)
	}
	// File must not have been touched.
	got, _ := os.ReadFile(target)
	if string(got) != "hello" {
		t.Errorf("file was modified despite no match: %q", got)
	}
}

func TestExecute_Edit_MultipleMatches_DefaultsToError(t *testing.T) {
	dir := installTempPolicy(t)
	target := filepath.Join(dir, "dup.txt")
	// Two occurrences of "foo" — by default the edit refuses
	// to touch a non-unique match.
	if err := os.WriteFile(target, []byte("foo\nbar\nfoo\n"), 0644); err != nil {
		t.Fatal(err)
	}

	s := &Skill{}
	in := `{"operation":"edit","path":"` + filepath.ToSlash(target) +
		`","search_text":"foo","new_text":"FOO"}`
	out, err := s.Execute(context.Background(), in)
	if err == nil {
		t.Fatalf("expected error for ambiguous match, got out=%q", out)
	}
	if !strings.Contains(err.Error(), "matches 2") {
		t.Errorf("expected 'matches 2' in error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "replace_all") {
		t.Errorf("error should mention replace_all, got: %v", err)
	}
	// File must not have been touched.
	got, _ := os.ReadFile(target)
	if string(got) != "foo\nbar\nfoo\n" {
		t.Errorf("file was modified despite ambiguous match: %q", got)
	}
}

func TestExecute_Edit_MultipleMatches_WithReplaceAll(t *testing.T) {
	dir := installTempPolicy(t)
	target := filepath.Join(dir, "dup.txt")
	if err := os.WriteFile(target, []byte("foo\nbar\nfoo\n"), 0644); err != nil {
		t.Fatal(err)
	}

	s := &Skill{}
	in := `{"operation":"edit","path":"` + filepath.ToSlash(target) +
		`","search_text":"foo","new_text":"FOO","replace_all":true}`
	out, err := s.Execute(context.Background(), in)
	if err != nil {
		t.Fatalf("edit: %v (out=%q)", err, out)
	}
	if !strings.Contains(out, "Edited 2") {
		t.Errorf("expected 'Edited 2' in result, got %q", out)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "FOO\nbar\nFOO\n" {
		t.Errorf("file content wrong: %q", got)
	}
}

func TestExecute_Edit_SandboxBlocksWrite(t *testing.T) {
	// Set up a policy that denies *.locked. Ask the skill to
	// edit a .locked file. Should be refused before any read.
	saved := policy.Global()
	t.Cleanup(func() { policy.SetGlobal(saved) })
	dir := t.TempDir()
	policy.SetGlobal(&policy.PathPolicy{
		BaseDir:        dir,
		DenyWriteGlobs: []string{`**/*.locked`},
	})
	target := filepath.Join(dir, "data.locked")
	if err := os.WriteFile(target, []byte("foo\n"), 0644); err != nil {
		t.Fatal(err)
	}

	s := &Skill{}
	in := `{"operation":"edit","path":"` + filepath.ToSlash(target) +
		`","search_text":"foo","new_text":"bar"}`
	out, err := s.Execute(context.Background(), in)
	if err == nil {
		t.Fatalf("expected sandbox denial, got out=%q", out)
	}
	if !strings.Contains(err.Error(), "denied") && !strings.Contains(err.Error(), "deny") {
		t.Errorf("expected 'denied' in error, got: %v", err)
	}
	// File must be unchanged.
	got, _ := os.ReadFile(target)
	if string(got) != "foo\n" {
		t.Errorf("file was modified despite sandbox denial: %q", got)
	}
}

func TestExecute_Edit_MissingSearchText_Errors(t *testing.T) {
	dir := installTempPolicy(t)
	target := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(target, []byte("anything"), 0644); err != nil {
		t.Fatal(err)
	}

	s := &Skill{}
	// search_text is empty — should be rejected with a clear message.
	in := `{"operation":"edit","path":"` + filepath.ToSlash(target) +
		`","search_text":"","new_text":"x"}`
	out, err := s.Execute(context.Background(), in)
	if err == nil {
		t.Fatalf("expected error for empty search_text, got out=%q", out)
	}
	if !strings.Contains(err.Error(), "search_text") {
		t.Errorf("error should mention search_text, got: %v", err)
	}
}

func TestExecute_Edit_UnknownOperation_Errors(t *testing.T) {
	// New operation enum value, make sure we still reject garbage.
	s := &Skill{}
	in := `{"operation":"frobnicate","path":"/tmp/x"}`
	_, err := s.Execute(context.Background(), in)
	if err == nil {
		t.Fatal("expected error for unknown operation")
	}
	if !strings.Contains(err.Error(), "frobnicate") {
		t.Errorf("error should mention bad op name, got: %v", err)
	}
}
