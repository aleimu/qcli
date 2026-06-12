// Package memory provides two-tier fact storage for qcli:
//
//   - WorkingMemory: in-process, ephemeral, lost on process exit.
//     Use for "this session only" facts (e.g. the user asked us to
//     use a specific output format in this run).
//
//   - LongTermMemory: persisted as JSONL on disk, survives process
//     exit. Loaded at startup, written through on every change.
//     Used for "the user told me this last week" facts (project
//     conventions, API keys the user mentioned, etc.).
//
// Two storage locations are supported:
//
//   - User-level:    ~/.qcli/memory.jsonl  (personal, cross-project)
//   - Project-level: <cwd>/.qcli/memory.jsonl  (project-specific,
//     overrides user-level on key collision).
//
// Design choices (see doc/CONTEXT_MEMORY_PLAN.md for the full
// rationale, search for "internal/memory"):
//
//   - JSONL (one entry per line), not JSON array: append-only,
//     corruption-isolated (one bad line does not lose the rest),
//     grep-friendly for manual editing.
//   - key + tags + value, not free text: lets the LLM recall a
//     specific fact by key without pulling in all the rest.
//   - Project overrides user (no merge): the result is explainable.
//   - No TTL: working memory is already ephemeral; long-term is
//     forever. If a user wants to "forget", they call Forget.
package memory

import (
	"errors"
	"strings"
	"sync"
	"time"
)

// Entry is one remembered fact. We use a key + value + tags shape
// (not free text) so the LLM can recall a specific fact by key
// without the whole store being injected into its context window.
type Entry struct {
	// Key uniquely identifies the fact within a memory layer.
	// Required, case-sensitive, max 100 chars (enforced in
	// Validate). Use snake_case for portability across languages.
	Key string `json:"key"`

	// Value is the fact body. May be any UTF-8 text. There is no
	// upper limit — but the LLM should keep values short enough
	// to fit in a recall result without inflating context.
	Value string `json:"value"`

	// Tags categorize the fact for filtered search. Optional.
	// Convention: lowercase, short nouns ("style", "verify", "api").
	Tags []string `json:"tags,omitempty"`

	// Source tracks who/what wrote the entry. Conventional values:
	//   "user"    - the user told us directly
	//   "agent"   - the model inferred this and stored it
	//   "tool:<name>" - a tool result (e.g. "tool:file_edit")
	// Empty means unspecified.
	Source string `json:"source,omitempty"`

	// Created is when the fact was first recorded.
	Created time.Time `json:"created"`

	// Updated is the last modification time. For first writes,
	// Created == Updated.
	Updated time.Time `json:"updated"`
}

// MaxKeyLen caps keys at 100 chars. Long keys are almost always a
// sign of over-specification ("the_user_said_to_use_tabs_for_go_files"
// should be "go_indent_style"). Validation rejects them with a
// clear error rather than silently truncating.
const MaxKeyLen = 100

// Validate checks the Entry's invariants. Called by Set before
// accepting a write. Returns nil if the entry is well-formed.
//
// We check key but not value (value can be any text, including
// empty if the user wants to "clear" a key), and not tags (any
// list is valid, including nil).
func (e *Entry) Validate() error {
	if e.Key == "" {
		return errors.New("memory: key is required")
	}
	if len(e.Key) > MaxKeyLen {
		return errors.New("memory: key too long (max " +
			itoa(MaxKeyLen) + " chars)")
	}
	if strings.ContainsAny(e.Key, " \t\n\r") {
		return errors.New("memory: key may not contain whitespace")
	}
	return nil
}

// itoa is a small helper so we don't pull in strconv just for one
// use in error messages. Kept private — callers should not depend
// on it.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// WorkingMemory is the in-process, ephemeral store. It is the
// first place every read looks, and the only place writes go
// without touching disk.
//
// Methods are safe for concurrent use; reads take an RLock, writes
// take the full Lock. A single WorkingMemory is shared between the
// parent agent loop and any sub-agents (sub-agents each get a
// private WorkingMemory so they cannot pollute the parent's).
type WorkingMemory struct {
	mu      sync.RWMutex
	entries map[string]Entry
}

// NewWorkingMemory creates an empty in-process store.
func NewWorkingMemory() *WorkingMemory {
	return &WorkingMemory{entries: make(map[string]Entry)}
}

// Remember stores value under key. Returns an error if key fails
// validation. Overwrites silently if the key already exists; the
// caller can call List first if it wants to detect collisions.
//
// We do not sort/normalize tags; the caller is responsible for
// convention (e.g. "use the same tag set for similar facts"). This
// keeps the API small.
func (w *WorkingMemory) Remember(key, value, source string, tags ...string) error {
	if w == nil {
		return errors.New("memory: nil WorkingMemory")
	}
	now := time.Now().UTC()
	e := Entry{
		Key:     key,
		Value:   value,
		Tags:    append([]string(nil), tags...),
		Source:  source,
		Created: now,
		Updated: now,
	}
	if err := e.Validate(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if existing, ok := w.entries[key]; ok {
		e.Created = existing.Created // preserve original created time
	}
	w.entries[key] = e
	return nil
}

// Recall returns the entry for key and whether it was found.
// O(1) hash lookup.
func (w *WorkingMemory) Recall(key string) (Entry, bool) {
	if w == nil {
		return Entry{}, false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	e, ok := w.entries[key]
	return e, ok
}

// Forget removes a key. Returns true if it was present.
func (w *WorkingMemory) Forget(key string) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.entries[key]
	if ok {
		delete(w.entries, key)
	}
	return ok
}

// Search returns entries matching the query (case-insensitive
// substring on key+value) AND any of the tags (OR). If tags is
// empty, no tag filter is applied.
//
// The match is intentionally fuzzy — we want the LLM to be able to
// do "list everything related to indenting" without remembering the
// exact key. For exact lookups, use Recall.
func (w *WorkingMemory) Search(query string, tags ...string) []Entry {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	q := strings.ToLower(strings.TrimSpace(query))
	tagSet := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		tagSet[strings.ToLower(t)] = struct{}{}
	}
	var out []Entry
	for _, e := range w.entries {
		// tag filter (OR semantics)
		if len(tagSet) > 0 {
			hit := false
			for _, t := range e.Tags {
				if _, ok := tagSet[strings.ToLower(t)]; ok {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		// query filter (substring, case-insensitive)
		if q != "" {
			lowerKey := strings.ToLower(e.Key)
			lowerVal := strings.ToLower(e.Value)
			if !strings.Contains(lowerKey, q) && !strings.Contains(lowerVal, q) {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

// List returns all entries. Used by the `list` skill action; the
// result may be large so the skill should truncate for display.
func (w *WorkingMemory) List() []Entry {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make([]Entry, 0, len(w.entries))
	for _, e := range w.entries {
		out = append(out, e)
	}
	return out
}

// Size returns the number of entries. Cheap; uses RLock.
func (w *WorkingMemory) Size() int {
	if w == nil {
		return 0
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return len(w.entries)
}

// LongTermMemory is the on-disk JSONL store. It is loaded at
// startup and rewritten in full on Forget (deletes are a special
// case — we rewrite without the deleted key). Appends (Remember
// with a new key, or updates to an existing key) are appended to
// the file. This avoids re-reading the whole file on every write.
//
// Thread-safety: all public methods take the mutex. The on-disk
// file is also protected by the same mutex — concurrent Remember
// calls will see each other before they hit disk.
type LongTermMemory struct {
	mu          sync.Mutex
	path        string
	entries     map[string]Entry
	loadedMtime time.Time // mtime at Load or last Save; zero = unknown
}

// NewLongTermMemory returns a LongTermMemory bound to the given
// path. The file is NOT loaded until Load is called — this lets
// callers decide whether to load (CLI startup) or just append
// (test fixtures).
func NewLongTermMemory(path string) *LongTermMemory {
	return &LongTermMemory{
		path:    path,
		entries: make(map[string]Entry),
	}
}

// Path returns the file path the store is bound to.
func (l *LongTermMemory) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Size returns the number of loaded entries.
func (l *LongTermMemory) Size() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// HasKey reports whether the long-term store has an entry for key
// (in memory). Used by the conflict-resolution layer in Manager to
// decide whether to ask long-term.
func (l *LongTermMemory) HasKey(key string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.entries[key]
	return ok
}

// Lookup returns the entry for key. Used by Manager for project-
// overrides-user resolution: long-term may be the "winner" after
// working misses.
func (l *LongTermMemory) Lookup(key string) (Entry, bool) {
	if l == nil {
		return Entry{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	return e, ok
}

// ListAll returns a copy of all entries. Used by the conflict-
// resolution merge.
func (l *LongTermMemory) ListAll() []Entry {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Entry, 0, len(l.entries))
	for _, e := range l.entries {
		out = append(out, e)
	}
	return out
}

// Forget removes a key from the in-memory map and rewrites the
// file. Returns true if the key was present. The whole-file
// rewrite is what removes the entry from disk — append-only
// would leave it lingering until next Save.
//
// We provide this as a public method (not just a memory-only
// delete) because the skill layer's "forget" operation needs to
// make the deletion durable, and we want all the locking and
// save-error handling in one place.
func (l *LongTermMemory) Forget(key string) (bool, error) {
	if l == nil {
		return false, errors.New("memory: nil LongTermMemory")
	}
	if l.path == "" {
		return false, errors.New("memory: empty path")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.entries[key]; !ok {
		return false, nil
	}
	delete(l.entries, key)
	// Save holds l.mu via the Save() method itself, but we are
	// already holding it. To avoid deadlock, we call the inner
	// saveLocked helper (defined in storage.go where the
	// os/filepath/json imports live).
	if err := l.saveLocked(); err != nil {
		return true, err
	}
	return true, nil
}
