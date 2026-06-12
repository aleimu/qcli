package skill

import (
	"fmt"
	"sync"

	"github.com/example/qcli/internal/llm"
)

// Registry manages skill registration.
type Registry struct {
	mu     sync.RWMutex
	skills map[string]Skill
}

// Global registry instance.
var globalRegistry = &Registry{skills: make(map[string]Skill)}

// Register registers a new skill.
func Register(s Skill) {
	globalRegistry.Register(s)
}

// Get retrieves a skill by name.
func Get(name string) (Skill, bool) {
	return globalRegistry.Get(name)
}

// List returns all registered skills.
func List() []Skill {
	return globalRegistry.List()
}

// GetSchemas returns all registered skill tool schemas.
func GetSchemas() []llm.ToolDefinition {
	return globalRegistry.GetSchemas()
}

// Register registers a skill. Panics if a skill with the same name is
// already registered — duplicate names almost always indicate a
// programming error (e.g. init() called twice, a skill file imported in
// two places) and silently overwriting would mask the bug. Tests that
// need to swap skills should use Unregister first.
func (r *Registry) Register(s Skill) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.skills[s.Name()]; exists {
		panic(fmt.Sprintf("skill %q already registered", s.Name()))
	}
	r.skills[s.Name()] = s
}

// Unregister removes a skill by name. Returns true if the skill existed.
// Intended for test isolation; production code should not unregister
// skills at runtime.
func (r *Registry) Unregister(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.skills[name]; !ok {
		return false
	}
	delete(r.skills, name)
	return true
}

// Get retrieves a skill.
func (r *Registry) Get(name string) (Skill, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.skills[name]
	return s, ok
}

// List returns all skills.
func (r *Registry) List() []Skill {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]Skill, 0, len(r.skills))
	for _, s := range r.skills {
		result = append(result, s)
	}
	return result
}

// GetSchemas returns the OpenAI tool schemas for all registered skills.
func (r *Registry) GetSchemas() []llm.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	schemas := make([]llm.ToolDefinition, 0, len(r.skills))
	for _, s := range r.skills {
		schemas = append(schemas, s.ToolSchema())
	}
	return schemas
}

// EnsureRegistered checks if skill exists, returns error if not.
func EnsureRegistered(name string) error {
	if _, ok := Get(name); !ok {
		return fmt.Errorf("skill not found: %s", name)
	}
	return nil
}

// Unregister removes a skill by name (test convenience).
func Unregister(name string) bool {
	return globalRegistry.Unregister(name)
}
