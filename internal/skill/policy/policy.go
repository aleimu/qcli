// Package policy provides path-based access control for qcli skills.
//
// The policy is configured once at startup (typically from config.yaml),
// then queried by individual skills via the global singleton returned
// by Global(). Skills that want enforcement implement the PolicyAware
// interface from the parent skill package.
package policy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// DefaultDenyWrite is the built-in denylist applied when the user does
// not configure a sandbox block. It is intentionally conservative:
// security-sensitive paths that almost never need to be touched by
// an AI assistant.
var DefaultDenyWrite = []string{
	"~/.ssh/**",
	"~/.aws/**",
	"~/.gnupg/**",
	"~/.kube/**",
	"~/.docker/config.json",
	"~/.npmrc",
	"~/.pypirc",
	"~/.netrc",
	// Windows system / program directories.
	`C:\Windows\**`,
	`C:\Program Files\**`,
	`C:\Program Files (x86)\**`,
	`C:\ProgramData\**`,
	// Unix system / log directories.
	"/etc/**",
	"/var/log/**",
	"/boot/**",
	// /private/etc is the macOS symlink for /etc.
	"/private/etc/**",
}

// PathPolicy describes where skills may write.
//
// DenyWrite patterns are evaluated first; if a path matches any of
// them, the write is rejected UNLESS it also matches an AllowWrite
// pattern (allow wins over deny). Both lists use doublestar globs
// ("**" matches any number of path components).
type PathPolicy struct {
	// DenyWriteGlobs are patterns that the model may never write to.
	// Read operations are not gated.
	DenyWriteGlobs []string

	// AllowWriteGlobs are patterns that override DenyWrite. Use this
	// to punch a hole in a denied directory (e.g. allow writing to
	// a specific project subfolder under C:\ProgramData\).
	AllowWriteGlobs []string

	// BaseDir, if non-empty, is the directory all relative paths
	// are resolved against for the shell skill. The shell process
	// is launched with this as its working directory and cannot
	// easily escape (file skill always uses absolute paths after
	// Resolve()).
	//
	// Empty = use process cwd.
	BaseDir string
}

var (
	globalMu sync.RWMutex
	global   = defaultPolicy()
)

// SetGlobal replaces the process-wide policy. Pass nil to restore defaults.
func SetGlobal(p *PathPolicy) {
	globalMu.Lock()
	defer globalMu.Unlock()
	if p == nil {
		global = defaultPolicy()
		return
	}
	global = p
}

// Global returns the current process-wide policy. The returned pointer
// is shared; do not mutate it.
func Global() *PathPolicy {
	globalMu.RLock()
	defer globalMu.RUnlock()
	return global
}

// Resolve turns a relative-or-absolute path into an absolute, cleaned path
// suitable for permission checks. It does NOT check permission — use
// CanWrite for that.
func (p *PathPolicy) Resolve(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("empty path")
	}
	// Expand a leading "~" or "~/" to the user's home directory.
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve ~: %w", err)
		}
		path = filepath.Join(home, path[1:])
	}
	// Normalize separators to the OS-native form before abs-cleaning.
	path = filepath.FromSlash(path)
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// CanWrite returns nil if absPath is allowed to be written, or a
// descriptive error if the path matches a deny rule with no matching
// allow rule.
//
// absPath MUST be an absolute, cleaned path (use Resolve first).
func (p *PathPolicy) CanWrite(absPath string) error {
	absPath = filepath.Clean(absPath)

	deny := expandPatterns(p.DenyWriteGlobs)
	allow := expandPatterns(p.AllowWriteGlobs)

	if _, ok := matchAny(allow, absPath); ok {
		return nil
	}
	if matched, ok := matchAny(deny, absPath); ok {
		return fmt.Errorf("sandbox denied: %s matches deny pattern %q", absPath, matched)
	}
	return nil
}

func defaultPolicy() *PathPolicy {
	return &PathPolicy{
		DenyWriteGlobs: append([]string(nil), DefaultDenyWrite...),
	}
}

// expandPatterns resolves "~" in each pattern against the user's home
// directory. The returned patterns are absolute.
//
// Empty / whitespace-only patterns are dropped: an accidental blank line
// in a YAML list (e.g. `deny_write: [""]`) used to match every path
// because filepath.Match("") returns true. We now silently filter those
// out so they cannot brick the sandbox.
func expandPatterns(patterns []string) []string {
	home, _ := os.UserHomeDir()
	out := make([]string, 0, len(patterns))
	for _, pat := range patterns {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		if home != "" && (pat == "~" || strings.HasPrefix(pat, "~/") || strings.HasPrefix(pat, "~\\")) {
			pat = filepath.Join(home, pat[1:])
		}
		// Convert forward slashes to native so that Windows-style
		// patterns in config ("~/.ssh/**") match paths produced by
		// filepath.Abs.
		pat = filepath.FromSlash(pat)
		out = append(out, filepath.Clean(pat))
	}
	return out
}

// matchAny returns (pattern, true) for the first pattern that matches
// path, or ("", false) if none. Empty patterns are skipped — they are
// already filtered by expandPatterns, but a caller could still pass
// unfiltered input; defending here costs nothing.
func matchAny(patterns []string, path string) (string, bool) {
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if matchGlob(pat, path) {
			return pat, true
		}
	}
	return "", false
}

func matchGlob(pattern, path string) bool {
	// PR0 fix: filepath.Match("", anything) returns true in Go, which
	// would let a stray empty pattern match every path. Filter here
	// so the function is safe to call from any caller, not just via
	// matchAny.
	if pattern == "" {
		return false
	}
	// filepath.Match doesn't support **; emulate it.
	if !strings.Contains(pattern, "**") {
		if matched, err := filepath.Match(pattern, path); err == nil && matched {
			return true
		}
		// If the pattern has no separator, also try matching it
		// against each path component (so "*.txt" matches "foo.txt"
		// under any directory).
		if !strings.Contains(pattern, string(filepath.Separator)) {
			for _, part := range strings.Split(path, string(filepath.Separator)) {
				if m, _ := filepath.Match(pattern, part); m {
					return true
				}
			}
		}
		return false
	}

	// Handle ** via segment-based matching.
	return matchDoubleStar(pattern, path)
}

func matchDoubleStar(pattern, path string) bool {
	patParts := strings.Split(pattern, string(filepath.Separator))
	pathParts := strings.Split(path, string(filepath.Separator))
	return matchParts(patParts, pathParts)
}

func matchParts(pat, path []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive "**"
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				// trailing "**" matches everything
				return true
			}
			// Try matching the rest of the pattern at every suffix of path.
			for i := 0; i <= len(path); i++ {
				if matchParts(pat[1:], path[i:]) {
					return true
				}
			}
			return false
		}
		if len(path) == 0 {
			return false
		}
		// Use filepath.Match for the single segment.
		matched, err := filepath.Match(pat[0], path[0])
		if err != nil || !matched {
			return false
		}
		pat = pat[1:]
		path = path[1:]
	}
	return len(path) == 0
}
