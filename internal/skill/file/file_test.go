// File skill tests. Three cases per PR2 of doc/PLAN.md:
//   1. Reading a non-existent file returns an error (not a silent "")
//   2. Writing to a path blocked by the sandbox returns "sandbox denied"
//   3. Malformed JSON input returns an error
//
// We always save/restore the global policy because the sandbox test
// installs a deny rule that we don't want to leak into other tests.
package file

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/example/qcli/internal/skill/policy"
)

// TestExecute_ReadMissingFile_Errors confirms that a "read" against a
// path that doesn't exist surfaces a non-empty error. Earlier code
// could silently return "" which the LLM might mistake for success.
func TestExecute_ReadMissingFile_Errors(t *testing.T) {
	dir := t.TempDir()
	ghost := filepath.Join(dir, "does-not-exist.txt")

	s := &Skill{}
	out, err := s.Execute(context.Background(), `{"operation":"read","path":"`+filepath.ToSlash(ghost)+`"}`)
	if err == nil {
		t.Fatalf("expected error reading missing file, got out=%q err=nil", out)
	}
	if out != "" {
		t.Errorf("expected empty out on error, got %q", out)
	}
}

// TestExecute_WriteBlockedBySandbox sets up a policy that denies writes
// outside the temp dir, then asks the skill to write into t.TempDir().
// Should succeed. Then asks it to write into a known blocked path
// (the system /etc, or an arbitrary forbidden pattern) and asserts the
// error mentions the sandbox.
//
// We use a deny pattern of `*.locked` rather than a system path so the
// test works on every OS without sudo.
func TestExecute_WriteBlockedBySandbox(t *testing.T) {
	// Snapshot the global policy and restore on cleanup. We must
	// restore to a known state because other tests may install their
	// own policies.
	saved := policy.Global()
	t.Cleanup(func() { policy.SetGlobal(saved) })

	dir := t.TempDir()
	// Allow writes only inside the temp dir; deny everything with the
	// .locked suffix as a quick sentinel pattern.
	policy.SetGlobal(&policy.PathPolicy{
		BaseDir:        dir,
		DenyWriteGlobs: []string{`**/*.locked`},
	})

	s := &Skill{}
	ctx := context.Background()

	// (a) write inside base_dir should succeed.
	ok := filepath.Join(dir, "ok.txt")
	out, err := s.Execute(ctx, `{"operation":"write","path":"`+filepath.ToSlash(ok)+`","content":"hello"}`)
	if err != nil {
		t.Fatalf("write inside base_dir failed: %v (out=%q)", err, out)
	}

	// (b) write to a .locked path should be denied.
	bad := filepath.Join(dir, "data.locked")
	out, err = s.Execute(ctx, `{"operation":"write","path":"`+filepath.ToSlash(bad)+`","content":"x"}`)
	if err == nil {
		t.Fatalf("expected sandbox deny for .locked path, got out=%q err=nil", out)
	}
	if !strings.Contains(err.Error(), "denied") && !strings.Contains(err.Error(), "deny") {
		t.Errorf("expected sandbox deny error, got: %v", err)
	}
	// And the file must NOT exist on disk.
	if _, statErr := os.Stat(bad); statErr == nil {
		t.Errorf("sandbox should have prevented file creation: %s exists", bad)
	}
}

// TestExecute_JSONMalformed_Errors checks that garbage input is rejected
// at the parse step, not silently passed to the OS layer.
func TestExecute_JSONMalformed_Errors(t *testing.T) {
	s := &Skill{}
	cases := []string{
		``,                    // empty
		`not even json`,       // free text
		`{`,                   // truncated
		`{"operation":"read"}`, // missing required "path"
	}
	for _, input := range cases {
		out, err := s.Execute(context.Background(), input)
		if err == nil {
			t.Errorf("input=%q: expected error, got out=%q", input, out)
		}
	}
}
