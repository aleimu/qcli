// Registry tests. Two cases per PR2 of doc/PLAN.md:
//   1. Duplicate name panics (defensive — see registry.go docstring)
//   2. Unregister removes the skill from the list
//
// IMPORTANT: these tests mutate the global registry. Cleanup hooks
// unregister test-only skills so other tests aren't affected.
package skill

import (
	"context"
	"testing"

	"github.com/example/qcli/internal/llm"
)

// fakeSkill is a minimal Skill implementation for testing the registry.
// We don't depend on any real skill (file/shell) so the test stays
// hermetic and order-independent.
type fakeSkill struct {
	name string
}

func (f *fakeSkill) Name() string        { return f.name }
func (f *fakeSkill) Description() string { return "fake" }
func (f *fakeSkill) Execute(_ context.Context, _ string) (string, error) {
	return "", nil
}
func (f *fakeSkill) ToolSchema() llm.ToolDefinition {
	return llm.NewFunctionTool(f.name, "fake", map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	})
}

// TestRegister_DuplicateName_Panics asserts that Register panics when a
// skill with the same Name() is already in the global registry. This
// guards against double-init bugs that would otherwise silently
// overwrite one skill with another.
func TestRegister_DuplicateName_Panics(t *testing.T) {
	// Make sure the test skill isn't already there from a previous run.
	Unregister("dup-skill")
	t.Cleanup(func() { Unregister("dup-skill") })

	Register(&fakeSkill{name: "dup-skill"})

	defer func() {
		r := recover()
		if r == nil {
			t.Errorf("expected panic on duplicate Register, got none")
		} else {
			t.Logf("got expected panic: %v", r)
		}
	}()
	Register(&fakeSkill{name: "dup-skill"})
}

// TestUnregister_RemovesFromList verifies the basic lifecycle:
// Register → Get/List see it → Unregister → Get returns false, List omits it.
func TestUnregister_RemovesFromList(t *testing.T) {
	Unregister("temp-skill")
	t.Cleanup(func() { Unregister("temp-skill") })

	Register(&fakeSkill{name: "temp-skill"})

	// Sanity: should be findable right after register.
	if _, ok := Get("temp-skill"); !ok {
		t.Fatalf("skill not found immediately after Register")
	}

	// Unregister returns true the first time, false the second.
	if !Unregister("temp-skill") {
		t.Errorf("first Unregister should return true (skill existed)")
	}
	if Unregister("temp-skill") {
		t.Errorf("second Unregister should return false (skill already gone)")
	}

	// Get should miss it now.
	if _, ok := Get("temp-skill"); ok {
		t.Errorf("Get should return false after Unregister")
	}

	// List should not contain it.
	for _, s := range List() {
		if s.Name() == "temp-skill" {
			t.Errorf("List still contains skill after Unregister: %v", s)
		}
	}
}
