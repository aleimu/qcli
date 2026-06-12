// Shell skill tests. Two cases per PR2 of doc/PLAN.md:
//   1. Cwd is locked to policy.BaseDir when the policy sets one
//   2. Context cancellation propagates to the child process
//
// We save/restore the global policy in case the cwd test installs a
// base_dir that other tests shouldn't see.
package shell

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/example/qcli/internal/skill/policy"
)

// TestExecute_CwdLocked installs a policy with BaseDir = t.TempDir()
// and then runs a command that prints its own working directory.
// Asserts that the printed cwd matches BaseDir, proving the shell
// process is locked there and cannot escape via the policy.
//
// We use `pwd` (Unix) / `(Get-Location).Path` (Windows) to ask the
// shell for its cwd. Each OS uses a different command but the
// principle is the same.
func TestExecute_CwdLocked(t *testing.T) {
	saved := policy.Global()
	t.Cleanup(func() { policy.SetGlobal(saved) })

	base := t.TempDir()
	policy.SetGlobal(&policy.PathPolicy{BaseDir: base})

	s := &Skill{}
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = "(Get-Location).Path"
	} else {
		cmd = "pwd"
	}

	out, err := s.Execute(context.Background(), BuildInput(cmd))
	if err != nil {
		t.Fatalf("Execute(%q) failed: %v (out=%q)", cmd, err, out)
	}
	// Compare cleaned absolute paths so trailing slashes / case
	// differences don't cause spurious failures.
	gotAbs, _ := filepath.Abs(strings.TrimSpace(out))
	wantAbs, _ := filepath.Abs(base)
	if !strings.EqualFold(gotAbs, wantAbs) {
		t.Errorf("cwd not locked: got %q, want %q (base_dir=%q)", gotAbs, wantAbs, base)
	}
}

// TestExecute_ContextCancel runs a command that takes several seconds
// and cancels its context after 50ms. Asserts that the child process
// is reaped (no error: exec: not started / no hang) within a reasonable
// timeout. We give a generous 5s budget so CI doesn't flake.
//
// On Windows, cancelling a powershell child is not always instant, so
// we accept either an error or an empty/short output as success.
func TestExecute_ContextCancel(t *testing.T) {
	saved := policy.Global()
	t.Cleanup(func() { policy.SetGlobal(saved) })
	// Empty BaseDir = process cwd, so the test runs wherever Go
	// decided to put us.
	policy.SetGlobal(&policy.PathPolicy{})

	s := &Skill{}
	ctx, cancel := context.WithCancel(context.Background())

	// Long-running command. On Windows use Start-Sleep, on Unix `sleep`.
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = "Start-Sleep -Seconds 10"
	} else {
		cmd = "sleep 10"
	}

	done := make(chan struct {
		out string
		err error
	}, 1)

	go func() {
		out, err := s.Execute(ctx, BuildInput(cmd))
		done <- struct {
			out string
			err error
		}{out, err}
	}()

	// Give the child a moment to actually start, then cancel.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case res := <-done:
		// On Windows the kill is asynchronous; we accept either an
		// error or a quick return with whatever partial output
		// remained. The key assertion is that we returned at all.
		t.Logf("Execute returned: err=%v out.len=%d", res.err, len(res.out))
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return within 5s after context cancel — child is hanging")
	}
}
