package agent

// Test-only helpers for the agent package's skill registry.
// These are intentionally not exported; they live in a _test.go file
// so they only exist in test builds.

import (
	"github.com/example/qcli/internal/skill"
)

// snapshotRegistry records the current set of registered skill names.
// Used so a test can restore the registry state after it's done
// (necessary because the registry is a package-level singleton).
func snapshotRegistry() []string {
	list := skill.List()
	names := make([]string, 0, len(list))
	for _, s := range list {
		names = append(names, s.Name())
	}
	return names
}

// restoreRegistry unregisters every skill that was NOT in the snapshot.
func restoreRegistry(before []string) {
	beforeSet := make(map[string]bool, len(before))
	for _, n := range before {
		beforeSet[n] = true
	}
	for _, s := range skill.List() {
		if !beforeSet[s.Name()] {
			skill.Unregister(s.Name())
		}
	}
}

// registerForTest is sugar for skill.Register in test code.
func registerForTest(s skill.Skill) {
	skill.Register(s)
}
