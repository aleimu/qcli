// Package memory exposes qcli's persistent fact store as a
// callable tool. The model uses this to:
//
//   - remember a fact the user stated (key, value, optional tags)
//   - recall a specific fact by key
//   - forget a fact the user retracted
//   - search by substring or tag
//   - list all stored keys (truncated for context safety)
//
// Reads (recall / search / list) are routed through the Manager,
// which checks working memory first then long-term (project
// overrides user). Writes (remember / forget) go to BOTH layers
// (working: in-process; long-term: project layer if available,
// else user layer).
//
// The LLM-facing schema intentionally hides the layer plumbing.
// The skill's "remember" picks the right long-term destination
// automatically based on whether we're in a project (cwd contains
// .qcli/ or the user has configured a project path).
//
// Response format is a small plain-text block. The model
// interprets the text; we do not return JSON, because the
// OpenAI tool_call result is just a string and the model is
// better at parsing prose than at chasing nested structures.
package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/example/qcli/internal/llm"
	memorypkg "github.com/example/qcli/internal/memory"
)

// Skill implements the memory tool.
type Skill struct {
	mgr *memorypkg.Manager

	// ReadOnly, when true, causes write operations (remember,
	// forget) to touch the working memory only — they will NOT
	// append to or rewrite the long-term JSONL. Read operations
	// (recall, search, list) are unchanged: the long-term layers
	// are still consulted.
	//
	// Why this exists: sub-agents share the parent's long-term
	// memory for context (so the researcher sub-agent can recall
	// project conventions the parent already knows) but must not
	// be allowed to write to the parent's long-term — that would
	// leak the sub-task's transient findings into permanent,
	// cross-session storage. The subagent package creates a
	// read-only memory skill and passes it to the child loop.
	ReadOnly bool
}

// New creates a memory skill backed by the given manager.
// The manager may be nil — calls will return a friendly error
// rather than panicking, so an unconfigured qcli can still start.
func New(mgr *memorypkg.Manager) *Skill {
	return &Skill{mgr: mgr}
}

// NewReadOnly is like New but the returned skill refuses to write
// to long-term memory. Sub-agents use this so they can read parent
// long-term context without being able to leak writes back.
//
// Calls to remember/forget will still touch the working layer (so
// the sub-agent itself can use the fact within its own short life),
// but the long-term JSONL files are not modified. This is enforced
// at the skill boundary — we do not have to rewire the Manager.
func NewReadOnly(mgr *memorypkg.Manager) *Skill {
	return &Skill{mgr: mgr, ReadOnly: true}
}

// Name returns the skill name (used for tool_calls and registry).
func (s *Skill) Name() string { return "memory" }

// Description returns the LLM-facing description. This text
// is what the model reads in the system prompt to decide
// whether to call the tool. Keep it concise but explicit about
// WHEN to use it (e.g. "for facts that must survive across
// turns or sessions") so the model does not over-call.
func (s *Skill) Description() string {
	return "Store and retrieve persistent facts. Use remember/recall/forget for " +
		"specific keyed facts; use search to find facts by tag or substring. " +
		"Use proactively for any user-stated convention, project setting, or " +
		"decision that must survive across turns or sessions. Facts stored here " +
		"are not auto-injected into context — you must recall them explicitly."
}

// InputSchema is the JSON schema for the model's tool input. We
// keep it strict (enum on operation) so a typo produces a clear
// error rather than a silent no-op.
var InputSchema = `{
	"type": "object",
	"properties": {
		"operation": {"type": "string", "enum": ["remember", "recall", "forget", "search", "list"]},
		"key":       {"type": "string"},
		"value":     {"type": "string"},
		"query":     {"type": "string"},
		"tags":      {"type": "array", "items": {"type": "string"}}
	},
	"required": ["operation"]
}`

// args is the JSON shape we unmarshal Execute's input into.
// Pointer-free slices are fine here because we do not pass them
// across goroutine boundaries (Execute is synchronous).
type args struct {
	Operation string   `json:"operation"`
	Key       string   `json:"key,omitempty"`
	Value     string   `json:"value,omitempty"`
	Query     string   `json:"query,omitempty"`
	Tags      []string `json:"tags,omitempty"`
}

// Execute dispatches to the right operation. See ToolSchema for
// the full schema.
func (s *Skill) Execute(ctx context.Context, input string) (string, error) {
	if s.mgr == nil {
		return "", fmt.Errorf("memory skill not configured (no manager)")
	}
	var a args
	if err := json.Unmarshal([]byte(input), &a); err != nil {
		return "", fmt.Errorf("memory: invalid JSON: %w", err)
	}
	if a.Operation == "" {
		return "", fmt.Errorf("memory: missing required field 'operation' (want remember/recall/forget/search/list)")
	}
	switch a.Operation {
	case "remember":
		return s.opRemember(a)
	case "recall":
		return s.opRecall(a)
	case "forget":
		return s.opForget(a)
	case "search":
		return s.opSearch(a)
	case "list":
		return s.opList()
	default:
		return "", fmt.Errorf("memory: unknown operation %q (want remember/recall/forget/search/list)", a.Operation)
	}
}

// opRemember writes to BOTH the working and long-term layers. If
// the project layer is configured, the long-term write goes there
// (project overrides user — that's the rule); otherwise to user.
//
// We do not require Value to be non-empty: an empty value is a
// legitimate "clear this key" (the user retracted what they said
// before). The Manager's Forget is the right call for explicit
// removal, but if the model chose to remember k="" we honor it.
//
// Source is hardcoded to "agent" — the LLM initiated this, not
// the user. We keep a "tool:memory" tag so the audit trail is
// searchable.
func (s *Skill) opRemember(a args) (string, error) {
	if a.Key == "" {
		return "", fmt.Errorf("memory.remember: 'key' is required")
	}
	tags := a.Tags
	if len(tags) == 0 {
		tags = []string{"tool:memory"}
	} else {
		// ensure tool:memory is in the tag set so we can grep for
		// "what did the agent write" later
		hasTool := false
		for _, t := range tags {
			if t == "tool:memory" {
				hasTool = true
				break
			}
		}
		if !hasTool {
			tags = append(tags, "tool:memory")
		}
	}

	// Working layer: always
	if err := s.mgr.Working().Remember(a.Key, a.Value, "agent", tags...); err != nil {
		return "", err
	}
	// ReadOnly (sub-agent mode): the fact is stored in the
	// sub-agent's working memory only. Do NOT touch long-term —
	// the parent's persistent state stays clean.
	if s.ReadOnly {
		return fmt.Sprintf("remembered %q in working memory only (sub-agent read-only)", a.Key), nil
	}
	// Long-term: pick project if available, else user
	lt := s.mgr.ProjectLongTerm()
	target := "user-level"
	if lt != nil {
		target = "project-level"
	} else {
		lt = s.mgr.UserLongTerm()
	}
	if lt == nil {
		// No long-term configured. Working is enough for this
		// session; surface a warning so the caller knows.
		return fmt.Sprintf("remembered %q in working memory only (no long-term configured)", a.Key), nil
	}
	// Build the entry to append. We use the same Created/Updated
	// as the working layer to keep timestamps consistent.
	w, _ := s.mgr.Working().Recall(a.Key)
	if err := lt.AppendEntry(w); err != nil {
		return "", fmt.Errorf("memory.remember: write long-term: %w", err)
	}
	return fmt.Sprintf("remembered %q to %s long-term memory", a.Key, target), nil
}

// opRecall looks up a single key. We check working first (it
// always wins during a session because the user may have updated
// the fact mid-session), then fall through to long-term via
// the manager.
func (s *Skill) opRecall(a args) (string, error) {
	if a.Key == "" {
		return "", fmt.Errorf("memory.recall: 'key' is required")
	}
	if e, ok := s.mgr.Working().Recall(a.Key); ok {
		return formatHit(a.Key, e, "working"), nil
	}
	// Try long-term, project first
	if s.mgr.ProjectLongTerm() != nil {
		if e, ok := s.mgr.ProjectLongTerm().Lookup(a.Key); ok {
			return formatHit(a.Key, e, "project"), nil
		}
	}
	if s.mgr.UserLongTerm() != nil {
		if e, ok := s.mgr.UserLongTerm().Lookup(a.Key); ok {
			return formatHit(a.Key, e, "user"), nil
		}
	}
	return fmt.Sprintf("no entry for key %q", a.Key), nil
}

// opForget removes the key from BOTH layers. The long-term file
// is rewritten (via LongTermMemory.Forget) so the delete is
// durable. If the user wants only a session-scoped forget, they
// can use the working layer directly — but for the LLM's use,
// durable removal is the right default: "forget" should mean
// "gone".
func (s *Skill) opForget(a args) (string, error) {
	if a.Key == "" {
		return "", fmt.Errorf("memory.forget: 'key' is required")
	}
	// ReadOnly: drop from this sub-agent's working memory only.
	// The parent's long-term is untouched. This is what makes
	// "read-only" meaningful — without this branch, a sub-agent
	// could mass-delete the parent's permanent facts.
	if s.ReadOnly {
		deleted := s.mgr.Working().Forget(a.Key)
		if !deleted {
			return fmt.Sprintf("no entry for key %q in working memory (nothing to forget)", a.Key), nil
		}
		return fmt.Sprintf("forgot %q from working memory only (sub-agent read-only)", a.Key), nil
	}
	deleted := s.mgr.Working().Forget(a.Key)
	// Forget on long-term: pick the layer that owns the entry.
	// Project wins, same as for reads.
	if s.mgr.ProjectLongTerm() != nil && s.mgr.ProjectLongTerm().HasKey(a.Key) {
		ok, err := s.mgr.ProjectLongTerm().Forget(a.Key)
		if err != nil {
			return "", fmt.Errorf("memory.forget: save project: %w", err)
		}
		if ok {
			deleted = true
		}
	} else if s.mgr.UserLongTerm() != nil && s.mgr.UserLongTerm().HasKey(a.Key) {
		ok, err := s.mgr.UserLongTerm().Forget(a.Key)
		if err != nil {
			return "", fmt.Errorf("memory.forget: save user: %w", err)
		}
		if ok {
			deleted = true
		}
	}
	if !deleted {
		return fmt.Sprintf("no entry for key %q (nothing to forget)", a.Key), nil
	}
	return fmt.Sprintf("forgot %q from working memory and long-term", a.Key), nil
}

// opSearch returns matching entries as a formatted block. We
// dedupe across layers (project wins), then format. The result
// is truncated to a reasonable size so we do not blow up the
// model's context if the user has 500 entries.
func (s *Skill) opSearch(a args) (string, error) {
	tags := a.Tags
	query := a.Query
	// Combine working and long-term search
	hits := s.mgr.Working().Search(query, tags...)
	// Track which keys we already have from working
	seen := make(map[string]bool, len(hits))
	for _, h := range hits {
		seen[h.Key] = true
	}
	if s.mgr.ProjectLongTerm() != nil {
		for _, e := range s.mgr.ProjectLongTerm().ListAll() {
			if !seen[e.Key] && matchEntry(e, query, tags) {
				hits = append(hits, e)
				seen[e.Key] = true
			}
		}
	}
	if s.mgr.UserLongTerm() != nil {
		for _, e := range s.mgr.UserLongTerm().ListAll() {
			if !seen[e.Key] && matchEntry(e, query, tags) {
				hits = append(hits, e)
			}
		}
	}
	if len(hits) == 0 {
		return "no entries matched", nil
	}
	// Sort by key for stable output
	sort.Slice(hits, func(i, j int) bool { return hits[i].Key < hits[j].Key })
	var b strings.Builder
	for i, h := range hits {
		if i >= 20 {
			fmt.Fprintf(&b, "... (%d more matches truncated)\n", len(hits)-i)
			break
		}
		fmt.Fprintf(&b, "- %s\n", memorypkg.FormatEntryForDisplay(h))
	}
	return b.String(), nil
}

// opList returns keys (not values — list is meant to be cheap).
// We cap at 50 keys to keep context bounded. The model can
// follow up with search to see specific values.
func (s *Skill) opList() (string, error) {
	type keySrc struct {
		key string
		src string
	}
	var keys []keySrc
	seen := make(map[string]bool)
	for _, h := range s.mgr.Working().List() {
		keys = append(keys, keySrc{h.Key, "w"})
		seen[h.Key] = true
	}
	if s.mgr.ProjectLongTerm() != nil {
		for _, e := range s.mgr.ProjectLongTerm().ListAll() {
			if !seen[e.Key] {
				keys = append(keys, keySrc{e.Key, "p"})
				seen[e.Key] = true
			}
		}
	}
	if s.mgr.UserLongTerm() != nil {
		for _, e := range s.mgr.UserLongTerm().ListAll() {
			if !seen[e.Key] {
				keys = append(keys, keySrc{e.Key, "u"})
			}
		}
	}
	if len(keys) == 0 {
		return "no memory entries", nil
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].key < keys[j].key })
	var b strings.Builder
	for i, k := range keys {
		if i >= 50 {
			fmt.Fprintf(&b, "... (%d more keys truncated)\n", len(keys)-i)
			break
		}
		fmt.Fprintf(&b, "- %s  [%s]\n", k.key, srcLabel(k.src))
	}
	return b.String(), nil
}

// matchEntry is the long-term mirror of WorkingMemory.Search's
// filter. Duplicated here (not factored out) because we want
// each layer to be self-contained; the working layer's Search
// already encapsulates it.
func matchEntry(e memorypkg.Entry, query string, tags []string) bool {
	if len(tags) > 0 {
		hit := false
		for _, t := range e.Tags {
			for _, ft := range tags {
				if strings.EqualFold(t, ft) {
					hit = true
					break
				}
			}
			if hit {
				break
			}
		}
		if !hit {
			return false
		}
	}
	if query == "" {
		return true
	}
	q := strings.ToLower(query)
	return strings.Contains(strings.ToLower(e.Key), q) ||
		strings.Contains(strings.ToLower(e.Value), q)
}

func formatHit(key string, e memorypkg.Entry, layer string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (from %s) = %s", key, layer, e.Value)
	if len(e.Tags) > 0 {
		fmt.Fprintf(&b, " [tags: %s]", strings.Join(e.Tags, ", "))
	}
	return b.String()
}

func srcLabel(s string) string {
	switch s {
	case "w":
		return "working"
	case "p":
		return "project"
	case "u":
		return "user"
	default:
		return s
	}
}

// ToolSchema returns the OpenAI function-calling schema.
func (s *Skill) ToolSchema() llm.ToolDefinition {
	return llm.NewFunctionTool(
		"memory",
		"Store, retrieve, and search persistent facts across turns and sessions. "+
			"Use for user-stated conventions, project settings, or any decision that "+
			"must survive context limits. Facts are NOT auto-injected — you must "+
			"recall explicitly.",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"operation": map[string]any{
					"type":        "string",
					"description": "The memory operation: 'remember' (write key=value), 'recall' (read by key), 'forget' (delete key), 'search' (substring or tag), 'list' (all keys)",
					"enum":        []string{"remember", "recall", "forget", "search", "list"},
				},
				"key": map[string]any{
					"type":        "string",
					"description": "The fact key (required for remember/recall/forget). Use snake_case, max 100 chars, no whitespace.",
				},
				"value": map[string]any{
					"type":        "string",
					"description": "The fact value (required for remember). May be any text.",
				},
				"query": map[string]any{
					"type":        "string",
					"description": "Substring to search for in keys and values (used with 'search').",
				},
				"tags": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional tags for categorization. Used with 'search' to filter; auto-applied to 'remember'.",
				},
			},
			"required": []string{"operation"},
		},
	)
}
