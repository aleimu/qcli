package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// withPolicy temporarily installs a fresh policy for the duration of a
// single test, then restores the default. Tests should not depend on
// the global singleton's exact contents.
func withPolicy(t *testing.T, p *PathPolicy) {
	t.Helper()
	prev := Global()
	SetGlobal(p)
	t.Cleanup(func() { SetGlobal(prev) })
}

func TestPolicy_DefaultDenyWrite_BlocksSSH(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	denied := filepath.Join(home, ".ssh", "authorized_keys")

	p := defaultPolicy()
	if err := p.CanWrite(denied); err == nil {
		t.Fatalf("expected CanWrite(%q) to be blocked by default denylist", denied)
	}
}

func TestPolicy_DefaultDenyWrite_BlocksWindowsSystem(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only path")
	}
	denied := `C:\Windows\System32\drivers\etc\hosts`
	p := defaultPolicy()
	if err := p.CanWrite(denied); err == nil {
		t.Fatalf("expected CanWrite(%q) blocked", denied)
	}
}

func TestPolicy_DefaultDenyWrite_AllowsTmp(t *testing.T) {
	allowed, err := filepath.Abs(filepath.Join(os.TempDir(), "qcli-test.txt"))
	if err != nil {
		t.Fatal(err)
	}
	p := defaultPolicy()
	if err := p.CanWrite(allowed); err != nil {
		t.Fatalf("expected %q allowed, got %v", allowed, err)
	}
}

func TestPolicy_AllowOverridesDeny(t *testing.T) {
	home, _ := os.UserHomeDir()
	if home == "" {
		t.Skip("no home dir")
	}
	target := filepath.Join(home, ".ssh", "allowed_by_user")

	p := &PathPolicy{
		DenyWriteGlobs: []string{"~/.ssh/**"},
		AllowWriteGlobs: []string{
			"~/.ssh/allowed_by_user",
		},
	}
	if err := p.CanWrite(target); err != nil {
		t.Fatalf("expected %q allowed by allow-rule, got %v", target, err)
	}

	// But a sibling is still denied.
	other := filepath.Join(home, ".ssh", "id_rsa")
	if err := p.CanWrite(other); err == nil {
		t.Fatalf("expected %q still denied", other)
	}
}

func TestPolicy_Resolve_TildeExpansion(t *testing.T) {
	p := &PathPolicy{}
	abs, err := p.Resolve("~/.ssh/config")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(abs) {
		t.Fatalf("expected absolute, got %q", abs)
	}
	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".ssh", "config")
	if abs != expected {
		t.Fatalf("expected %q, got %q", expected, abs)
	}
}

func TestPolicy_Resolve_AbsoluteStaysAbsolute(t *testing.T) {
	if runtime.GOOS == "windows" {
		p := &PathPolicy{}
		got, err := p.Resolve(`C:\foo\bar.txt`)
		if err != nil {
			t.Fatal(err)
		}
		if got != `C:\foo\bar.txt` {
			t.Fatalf("expected unchanged, got %q", got)
		}
	} else {
		p := &PathPolicy{}
		got, err := p.Resolve("/etc/hosts")
		if err != nil {
			t.Fatal(err)
		}
		if got != "/etc/hosts" {
			t.Fatalf("expected unchanged, got %q", got)
		}
	}
}

func TestPolicy_MatchGlob_DoubleStar(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		// trailing **
		{"/tmp/**", "/tmp/foo", true},
		{"/tmp/**", "/tmp/foo/bar", true},
		{"/tmp/**", "/etc/foo", false},
		// leading **
		{"**/.ssh/**", "/home/u/.ssh/id_rsa", true},
		{"**/.ssh/**", ".ssh/id_rsa", true},
		// middle **
		{"/a/**/b", "/a/b", true},
		{"/a/**/b", "/a/x/b", true},
		{"/a/**/b", "/a/x/y/b", true},
		{"/a/**/b", "/a/x/y/c", false},
		// ** alone
		{"**", "anything/at/all", true},
		// empty pattern — must not match anything (PR0 fix).
		{"", "", false},
		{"", "/anywhere", false},
	}
	for _, c := range cases {
		// Normalize to OS separators so Windows tests don't break on /.
		pat := filepath.FromSlash(c.pattern)
		p := filepath.FromSlash(c.path)
		got := matchGlob(pat, p)
		if got != c.want {
			t.Errorf("matchGlob(%q, %q) = %v, want %v", pat, p, got, c.want)
		}
	}
}

// TestPolicy_ExpandPatterns_DropsEmpty guards the PR0 fix: a stray
// `deny_write: [""]` in config.yaml used to match every path. It must
// now be filtered out.
func TestPolicy_ExpandPatterns_DropsEmpty(t *testing.T) {
	expanded := expandPatterns([]string{"", "  ", "/tmp/**", "~/.ssh/**"})
	for _, p := range expanded {
		if p == "" {
			t.Fatalf("expandPatterns kept an empty entry: %v", expanded)
		}
	}
	// Sanity: the real patterns should still be present (after
	// FromSlash so Windows separators match).
	has := func(s string) bool {
		for _, p := range expanded {
			if p == filepath.FromSlash(s) || p == filepath.Clean(filepath.FromSlash(s)) {
				return true
			}
		}
		return false
	}
	if !has("/tmp/**") {
		t.Errorf("expected /tmp/** preserved (got %v)", expanded)
	}
	home, _ := os.UserHomeDir()
	if home != "" && !has(filepath.Join(home, ".ssh", "**")) {
		t.Errorf("expected ~/.ssh/** expanded to home, got %v", expanded)
	}
}

// TestPolicy_EmptyDenyInUserConfig_DoesNotDenyAll — the worst-case
// scenario we want to prevent: user accidentally writes
// `deny_write: [""]` in their config, which used to make CanWrite
// reject everything. With the fix, it falls back to the no-deny case
// (since the empty pattern is dropped).
func TestPolicy_EmptyDenyInUserConfig_DoesNotDenyAll(t *testing.T) {
	p := &PathPolicy{DenyWriteGlobs: []string{""}}
	abs, _ := filepath.Abs(filepath.Join(os.TempDir(), "qcli-test-empty-deny.txt"))
	if err := p.CanWrite(abs); err != nil {
		t.Fatalf("expected empty deny pattern to be a no-op, got %v", err)
	}
}

func TestSetGlobal_RestoresNil(t *testing.T) {
	original := Global()
	defer SetGlobal(original)

	SetGlobal(&PathPolicy{DenyWriteGlobs: []string{"/foo/**"}})
	if Global().DenyWriteGlobs[0] != "/foo/**" {
		t.Fatal("SetGlobal did not apply")
	}
	SetGlobal(nil)
	if len(Global().DenyWriteGlobs) == 0 {
		t.Fatal("SetGlobal(nil) should restore defaults, not empty policy")
	}
}
