package memory

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Load reads a JSONL file into the LongTermMemory. The file is
// expected to contain one JSON-encoded Entry per line; blank lines
// are skipped silently, malformed lines are skipped with a warning
// emitted to the provided warn func (may be nil to silence).
//
// The function is idempotent: a missing file is not an error (the
// store starts empty). A corrupt file is not fatal — each line is
// parsed independently, so one bad line does not lose the rest.
//
// The file's mtime is remembered for Save/append-change detection;
// see ShouldSave.
func (l *LongTermMemory) Load(warn func(line int, msg string)) error {
	if l == nil {
		return errors.New("memory: nil LongTermMemory")
	}
	if l.path == "" {
		return errors.New("memory: empty path")
	}
	f, err := os.Open(l.path)
	if err != nil {
		if os.IsNotExist(err) {
			// First run — empty store is fine. Do not warn.
			return nil
		}
		return fmt.Errorf("memory: open %s: %w", l.path, err)
	}
	defer f.Close()

	l.mu.Lock()
	defer l.mu.Unlock()

	// Start from empty — caller may have called Load twice; the
	// second call should be a fresh load, not a merge.
	l.entries = make(map[string]Entry)

	scanner := bufio.NewScanner(f)
	// Allow long lines (a value can be multi-KB). Default bufio
	// scanner has a 64K limit which truncates silently.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Bytes()
		// strip leading/trailing whitespace
		trimmed := bytesTrim(line)
		if len(trimmed) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(trimmed, &e); err != nil {
			if warn != nil {
				warn(lineNo, fmt.Sprintf("malformed line, skipped: %v", err))
			}
			continue
		}
		if e.Key == "" {
			if warn != nil {
				warn(lineNo, "entry with empty key, skipped")
			}
			continue
		}
		l.entries[e.Key] = e
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("memory: scan %s: %w", l.path, err)
	}

	// Remember the loaded mtime so Save can detect external
	// changes (e.g. user edited the file by hand). If the stat
	// fails, leave mtime as zero and treat as "always save".
	if st, err := os.Stat(l.path); err == nil {
		l.loadedMtime = st.ModTime()
	}
	return nil
}

// Save writes the current entries to the JSONL file. The write
// strategy is:
//
//   1. Write the new content to a temp file in the same directory.
//   2. fsync the temp file (durability on power loss).
//   3. Atomic rename over the original.
//
// The rename is atomic on POSIX and on Windows (MoveFileEx
// semantics as of Go 1.5+), so readers will see either the old
// version or the new version, never a half-written file.
//
// The whole-file rewrite (vs append) keeps the file compact: if a
// user Forgets a key, the rewrite is what removes it from disk.
func (l *LongTermMemory) Save() error {
	if l == nil {
		return errors.New("memory: nil LongTermMemory")
	}
	if l.path == "" {
		return errors.New("memory: empty path")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.saveLocked()
}

// saveLocked is Save's body minus the lock acquisition. Used by
// Forget (in memory.go) which already holds the mutex; taking it
// again would deadlock.
//
// Kept in storage.go because that's where the os/filepath/json
// imports live. The two files are part of the same package so
// the function is callable from memory.go without export.
func (l *LongTermMemory) saveLocked() error {
	if dir := filepath.Dir(l.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("memory: mkdir %s: %w", dir, err)
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.path), ".memory-*.jsonl.tmp")
	if err != nil {
		return fmt.Errorf("memory: create temp: %w", err)
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "")
	for _, e := range l.entries {
		if err := enc.Encode(e); err != nil {
			tmp.Close()
			return fmt.Errorf("memory: encode: %w", err)
		}
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("memory: fsync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("memory: close temp: %w", err)
	}
	if err := os.Rename(tmpPath, l.path); err != nil {
		return fmt.Errorf("memory: rename: %w", err)
	}
	success = true
	if st, err := os.Stat(l.path); err == nil {
		l.loadedMtime = st.ModTime()
	}
	return nil
}

// AppendEntry writes a single entry to the JSONL file without
// rewriting the whole thing. Used by Remember when the key is
// new (not an update). For updates, the caller should use Save.
//
// We do this to avoid rewriting a 1000-line file on every key
// addition. The trade-off is that deleted keys linger in the file
// until Save is called; callers should call Save at shutdown to
// reconcile.
func (l *LongTermMemory) AppendEntry(e Entry) error {
	if l == nil {
		return errors.New("memory: nil LongTermMemory")
	}
	if l.path == "" {
		return errors.New("memory: empty path")
	}
	if err := e.Validate(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if dir := filepath.Dir(l.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("memory: mkdir %s: %w", dir, err)
		}
	}

	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("memory: open for append: %w", err)
	}
	defer f.Close()
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("memory: marshal: %w", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("memory: write: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("memory: fsync: %w", err)
	}
	l.entries[e.Key] = e
	if st, err := os.Stat(l.path); err == nil {
		l.loadedMtime = st.ModTime()
	}
	return nil
}

// ShouldSave reports whether the on-disk file has been modified
// since Load (e.g. by the user editing it). Returns false if mtime
// tracking is not available.
func (l *LongTermMemory) ShouldSave() bool {
	if l == nil || l.path == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.loadedMtime.IsZero() {
		return false
	}
	st, err := os.Stat(l.path)
	if err != nil {
		return false
	}
	return st.ModTime().After(l.loadedMtime)
}

// bytesTrim is a small helper to strip ASCII whitespace from both
// ends of a byte slice. We avoid strings.TrimSpace to keep this
// scanner-friendly (avoids an allocation per line).
func bytesTrim(b []byte) []byte {
	start := 0
	end := len(b)
	for start < end && isASCIISpace(b[start]) {
		start++
	}
	for end > start && isASCIISpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// Manager is the public-facing facade that ties Working and
// LongTerm together. The loop only ever talks to Manager, never
// to Working or LongTerm directly. This is what enforces:
//
//   - reads: working first, then long-term
//   - writes: both layers, with project-wins on conflict
//   - lists: union, with long-term as fallback
//
// The Manager is the only type that holds BOTH a working store
// and a long-term store. Sub-agents get a fresh Manager with an
// empty working store but the parent's long-term (read-only).
type Manager struct {
	working  *WorkingMemory
	userLT   *LongTermMemory // ~/.qcli/memory.jsonl — read/write
	projLT   *LongTermMemory // .qcli/memory.jsonl — overrides user; may be nil
}

// NewManager creates a Manager. userLT and projLT may be nil if
// the corresponding path does not exist yet (we create on first
// write).
func NewManager(working *WorkingMemory, userLT, projLT *LongTermMemory) *Manager {
	return &Manager{working: working, userLT: userLT, projLT: projLT}
}

// Working returns the in-process store. Used by the loop when it
// wants to seed the working memory with entries loaded from
// long-term at startup.
func (m *Manager) Working() *WorkingMemory {
	if m == nil {
		return nil
	}
	return m.working
}

// UserLongTerm returns the user-level long-term store. May be nil.
func (m *Manager) UserLongTerm() *LongTermMemory {
	if m == nil {
		return nil
	}
	return m.userLT
}

// ProjectLongTerm returns the project-level long-term store. May
// be nil if the project has no .qcli/memory.jsonl.
func (m *Manager) ProjectLongTerm() *LongTermMemory {
	if m == nil {
		return nil
	}
	return m.projLT
}

// ProjectPath returns the project-level long-term path (or empty
// if no project layer is configured). Used by the memory skill's
// "remember" action to decide WHERE to write.
func (m *Manager) ProjectPath() string {
	if m == nil || m.projLT == nil {
		return ""
	}
	return m.projLT.Path()
}

// SeedFromLongTerm populates the working memory from long-term,
// applying the project-wins-on-conflict rule. Called at startup so
// the LLM can recall project conventions from the very first turn.
//
// We do this once, not on every recall, so the working layer is
// cheap (hash lookups) and writes to long-term during the session
// do not retroactively change what's in working. The trade-off:
// if the user edits memory.jsonl by hand mid-session, they need to
// restart qcli for the change to take effect. We surface this in
// the docs.
func (m *Manager) SeedFromLongTerm() error {
	if m == nil || m.working == nil {
		return nil
	}
	// Load user-level first, then project-level overwrites.
	var seeded []Entry
	if m.userLT != nil {
		seeded = m.userLT.ListAll()
	}
	if m.projLT != nil {
		// For each project entry, overwrite the user one (if any).
		// Build a map for O(1) replace.
		byKey := make(map[string]Entry, len(seeded))
		for _, e := range seeded {
			byKey[e.Key] = e
		}
		for _, e := range m.projLT.ListAll() {
			byKey[e.Key] = e
		}
		seeded = seeded[:0]
		for _, e := range byKey {
			seeded = append(seeded, e)
		}
	}
	for _, e := range seeded {
		// Use the private setEntry to skip the redundant
		// re-validation and to preserve Created.
		m.working.setEntry(e)
	}
	return nil
}

// setEntry is a WorkingMemory helper that inserts an entry
// directly (no validation, no Created time rewrite). Used by
// SeedFromLongTerm.
func (w *WorkingMemory) setEntry(e Entry) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.entries == nil {
		w.entries = make(map[string]Entry)
	}
	w.entries[e.Key] = e
}

// FlushAtShutdown persists all long-term layers. Called from the
// loop's defer on graceful exit. Errors are returned to the
// caller; the loop logs them but does not abort.
func (m *Manager) FlushAtShutdown() error {
	if m == nil {
		return nil
	}
	var firstErr error
	if m.userLT != nil {
		if err := m.userLT.Save(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("user-level save: %w", err)
		}
	}
	if m.projLT != nil {
		if err := m.projLT.Save(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("project-level save: %w", err)
		}
	}
	return firstErr
}

// Now is exposed for testability — tests inject a fixed clock
// to avoid time.Now's monotonic surprises. The default is just
// a wrapper.
var Now = func() time.Time { return time.Now().UTC() }

// Silent is a no-op warn func for callers that don't want line
// warnings during Load. Used by tests that want clean output.
func Silent(line int, msg string) {}

// The following are used internally by Manager for write dispatch.
// Kept unexported to keep the public API minimal.

// writeTarget picks which long-term layer a Remember should go to.
// Project path (if configured) wins; otherwise user path. This is
// what the doc calls "project-wins" — it doesn't merge, it picks
// ONE destination.
func (m *Manager) writeTarget() *LongTermMemory {
	if m.projLT != nil {
		return m.projLT
	}
	return m.userLT
}

// formatEntry is used for human-readable output in skill responses.
// Kept here (not on Entry) so Entry stays a pure data type.
func formatEntry(e Entry) string {
	var b strings.Builder
	b.WriteString(e.Key)
	if len(e.Tags) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(e.Tags, ", "))
		b.WriteString("]")
	}
	b.WriteString(" = ")
	b.WriteString(e.Value)
	return b.String()
}

// FormatEntryForDisplay is the public version of formatEntry,
// for skill responses and log output. Exported so other packages
// (the memory skill, the future context-manager) can render an
// Entry without re-implementing the layout.
func FormatEntryForDisplay(e Entry) string {
	return formatEntry(e)
}
