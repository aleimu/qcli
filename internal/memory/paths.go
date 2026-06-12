package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DefaultUserPath is the user-level memory file. Resolved against
// the current user's home directory at startup; ~ is expanded.
// "~" alone (no /) is treated as home (so "~/.qcli/memory.jsonl"
// works as expected).
const DefaultUserPath = "~/.qcli/memory.jsonl"

// DefaultProjectPath is the project-level memory file, relative
// to the process working directory at the time Load is called.
// Convention: the dotfile goes inside .qcli/ (which is already
// excluded by qcli's .gitignore).
const DefaultProjectPath = ".qcli/memory.jsonl"

// ResolveUserPath expands ~ to the user's home directory and
// returns an absolute path. Returns the input unchanged if it
// contains no ~ — in that case we trust the caller to pass a
// path that makes sense in the current OS.
//
// Errors out if HOME (on Unix) or USERPROFILE (on Windows) is
// unset, since expanding ~ would produce a non-portable path.
func ResolveUserPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("memory: empty user-level path")
	}
	if !strings.HasPrefix(p, "~") {
		return filepath.Clean(p), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("memory: cannot expand ~ (no home dir): %w", err)
	}
	// "~" alone = entire home; "~/foo" = home + "/foo"
	if p == "~" {
		return home, nil
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		return filepath.Join(home, p[2:]), nil
	}
	// "~something" without slash — reject (no support for ~user syntax)
	return "", fmt.Errorf("memory: unsupported user-prefix in path %q (only '~' and '~/...' are supported)", p)
}

// ResolveProjectPath resolves a project-level path to an absolute
// path. If p is already absolute, it is returned as-is (after
// Clean). If p is relative, it is resolved against the given cwd;
// an empty cwd defaults to the process's current working
// directory.
//
// We separate cwd from ResolveUserPath because the project path is
// sometimes called from a test with a t.TempDir() to avoid
// touching the real filesystem.
func ResolveProjectPath(p, cwd string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("memory: empty project-level path")
	}
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("memory: cannot get cwd: %w", err)
		}
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	return filepath.Join(cwd, p), nil
}
