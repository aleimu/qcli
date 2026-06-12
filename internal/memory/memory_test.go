package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// ---- WorkingMemory ----

func TestWorking_RememberRecallForget(t *testing.T) {
	w := NewWorkingMemory()

	if err := w.Remember("tabs", "用 tabs 缩进", "user", "style"); err != nil {
		t.Fatalf("Remember failed: %v", err)
	}

	e, ok := w.Recall("tabs")
	if !ok {
		t.Fatalf("Recall missed after Remember")
	}
	if e.Value != "用 tabs 缩进" {
		t.Errorf("value mismatch: got %q", e.Value)
	}
	if len(e.Tags) != 1 || e.Tags[0] != "style" {
		t.Errorf("tags mismatch: %v", e.Tags)
	}
	if e.Source != "user" {
		t.Errorf("source mismatch: %q", e.Source)
	}
	if e.Created.IsZero() || e.Updated.IsZero() {
		t.Errorf("timestamps not set: created=%v updated=%v", e.Created, e.Updated)
	}

	// Forget removes
	if !w.Forget("tabs") {
		t.Errorf("Forget returned false on existing key")
	}
	if _, ok := w.Recall("tabs"); ok {
		t.Errorf("Recall found after Forget")
	}
	// Forget on missing key returns false
	if w.Forget("tabs") {
		t.Errorf("Forget returned true on missing key")
	}
}

func TestWorking_Remember_RejectsBadKey(t *testing.T) {
	w := NewWorkingMemory()
	cases := []string{
		"",                // empty
		"has space",       // whitespace
		"has\ttab",        // tab
		"has\nnewline",    // newline
		string(make([]byte, MaxKeyLen+1)), // too long
	}
	for _, k := range cases {
		if err := w.Remember(k, "v", ""); err == nil {
			t.Errorf("Remember(%q) should have failed", k)
		}
	}
}

func TestWorking_Remember_OverwritePreservesCreated(t *testing.T) {
	w := NewWorkingMemory()
	if err := w.Remember("k", "v1", "user"); err != nil {
		t.Fatal(err)
	}
	first, _ := w.Recall("k")
	// Sleep is not needed; time.Now() has sub-microsecond resolution
	// and the two calls happen back-to-back so the second is later.
	if err := w.Remember("k", "v2", "user"); err != nil {
		t.Fatal(err)
	}
	second, _ := w.Recall("k")
	if !second.Created.Equal(first.Created) {
		t.Errorf("Created changed on overwrite: was %v, now %v", first.Created, second.Created)
	}
	if !second.Updated.After(first.Updated) && !second.Updated.Equal(first.Updated) {
		t.Errorf("Updated did not advance: was %v, now %v", first.Updated, second.Updated)
	}
	if second.Value != "v2" {
		t.Errorf("value not updated: %q", second.Value)
	}
}

func TestWorking_Search(t *testing.T) {
	w := NewWorkingMemory()
	_ = w.Remember("go_indent", "用 tabs", "user", "style", "go")
	_ = w.Remember("py_indent", "用 4 空格", "user", "style", "python")
	_ = w.Remember("go_test", "go test ./...", "user", "verify", "go")

	// Substring search (case-insensitive)
	hits := w.Search("indent")
	if len(hits) != 2 {
		t.Errorf("substring search: got %d hits, want 2", len(hits))
	}

	// Tag-only filter
	hits = w.Search("", "go")
	if len(hits) != 2 {
		t.Errorf("tag search 'go': got %d hits, want 2", len(hits))
	}

	// Combined: substring + tag
	hits = w.Search("indent", "go")
	if len(hits) != 1 || hits[0].Key != "go_indent" {
		t.Errorf("combined search: got %+v, want [go_indent]", hits)
	}

	// Substring on value
	hits = w.Search("./...")
	if len(hits) != 1 || hits[0].Key != "go_test" {
		t.Errorf("value search: got %+v, want [go_test]", hits)
	}
}

func TestWorking_Remember_Concurrent(t *testing.T) {
	w := NewWorkingMemory()
	const N = 200
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func(i int) {
			defer wg.Done()
			_ = w.Remember("key", "value", "user")
		}(i)
	}
	wg.Wait()
	if w.Size() != 1 {
		t.Errorf("size after concurrent remember: %d, want 1", w.Size())
	}
}

func TestWorking_NilSafe(t *testing.T) {
	var w *WorkingMemory // nil
	if err := w.Remember("k", "v", ""); err == nil {
		t.Error("nil w Remember should error")
	}
	if _, ok := w.Recall("k"); ok {
		t.Error("nil w Recall should miss")
	}
	if w.Forget("k") {
		t.Error("nil w Forget should be false")
	}
	if w.Size() != 0 {
		t.Error("nil w Size should be 0")
	}
}

// ---- LongTermMemory: persistence roundtrip ----

func TestLongTerm_SaveLoadRoundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.jsonl")
	lt := NewLongTermMemory(path)
	if err := lt.AppendEntry(Entry{Key: "k1", Value: "v1", Source: "user"}); err != nil {
		t.Fatalf("AppendEntry k1: %v", err)
	}
	if err := lt.AppendEntry(Entry{Key: "k2", Value: "v2", Tags: []string{"style"}}); err != nil {
		t.Fatalf("AppendEntry k2: %v", err)
	}

	// New LongTermMemory, load the same file
	lt2 := NewLongTermMemory(path)
	if err := lt2.Load(nil); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if lt2.Size() != 2 {
		t.Errorf("size after reload: %d, want 2", lt2.Size())
	}
	e, ok := lt2.Lookup("k1")
	if !ok || e.Value != "v1" {
		t.Errorf("k1 lost: %+v", e)
	}
	e, ok = lt2.Lookup("k2")
	if !ok || len(e.Tags) != 1 || e.Tags[0] != "style" {
		t.Errorf("k2 lost tags: %+v", e)
	}
}

func TestLongTerm_Load_SkipsMalformedLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.jsonl")
	// Hand-write a file with one good and one bad line
	good := Entry{Key: "good", Value: "ok", Source: "user"}
	goodJSON, _ := json.Marshal(good)
	contents := append(append(goodJSON, '\n'), []byte("this is not json\n")...)
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		t.Fatal(err)
	}

	// Capture warnings
	var warnings []string
	warn := func(line int, msg string) {
		warnings = append(warnings, msg)
	}

	lt := NewLongTermMemory(path)
	if err := lt.Load(warn); err != nil {
		t.Fatalf("Load failed on mixed file: %v", err)
	}
	if lt.Size() != 1 {
		t.Errorf("expected 1 entry (the good one), got %d", lt.Size())
	}
	if len(warnings) != 1 {
		t.Errorf("expected 1 warning, got %d: %v", len(warnings), warnings)
	}
}

func TestLongTerm_Save_RemovesDeletedKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.jsonl")
	lt := NewLongTermMemory(path)
	if err := lt.AppendEntry(Entry{Key: "k1", Value: "v1"}); err != nil {
		t.Fatal(err)
	}
	if err := lt.AppendEntry(Entry{Key: "k2", Value: "v2"}); err != nil {
		t.Fatal(err)
	}
	if err := lt.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Wipe in-memory
	lt.mu.Lock()
	lt.entries = make(map[string]Entry)
	lt.mu.Unlock()
	// Reload
	if err := lt.Load(nil); err != nil {
		t.Fatal(err)
	}
	if lt.Size() != 2 {
		t.Errorf("size after save+reload: %d, want 2", lt.Size())
	}
	// Now drop k1 in memory and call Save again
	lt.mu.Lock()
	delete(lt.entries, "k1")
	lt.mu.Unlock()
	if err := lt.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Reload from disk
	lt2 := NewLongTermMemory(path)
	if err := lt2.Load(nil); err != nil {
		t.Fatal(err)
	}
	if lt2.Size() != 1 {
		t.Errorf("size after delete+save+reload: %d, want 1", lt2.Size())
	}
	if _, ok := lt2.Lookup("k1"); ok {
		t.Error("k1 should be gone after Save+reload")
	}
}

func TestLongTerm_Load_MissingFile_OK(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "does-not-exist.jsonl")
	lt := NewLongTermMemory(path)
	if err := lt.Load(nil); err != nil {
		t.Errorf("missing file should be a non-error: %v", err)
	}
	if lt.Size() != 0 {
		t.Errorf("missing file should yield empty store, got %d entries", lt.Size())
	}
}

func TestLongTerm_Save_CreatesParentDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deep", "memory.jsonl")
	lt := NewLongTermMemory(path)
	if err := lt.AppendEntry(Entry{Key: "k", Value: "v"}); err != nil {
		t.Fatalf("AppendEntry: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Errorf("parent dir not created: %v", err)
	}
}

// ---- Path resolution ----

func TestResolveUserPath(t *testing.T) {
	// ~ expansion against real home dir
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir; skipping ~ test")
	}
	got, err := ResolveUserPath("~/.qcli/memory.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".qcli/memory.jsonl")
	if got != want {
		t.Errorf("ResolveUserPath: got %q, want %q", got, want)
	}

	// Non-~ path returned cleaned
	got, err = ResolveUserPath("memory.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if got != "memory.jsonl" {
		t.Errorf("non-~ path: got %q, want %q", got, "memory.jsonl")
	}

	// ~user not supported
	if _, err := ResolveUserPath("~root/foo"); err == nil {
		t.Error("~user should be rejected")
	}

	// Empty rejected
	if _, err := ResolveUserPath(""); err == nil {
		t.Error("empty should be rejected")
	}
}

func TestResolveProjectPath(t *testing.T) {
	dir := t.TempDir()
	got, err := ResolveProjectPath(".qcli/memory.jsonl", dir)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, ".qcli", "memory.jsonl")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	// Absolute path returned as-is
	abs := filepath.Join(dir, "x.jsonl")
	got, err = ResolveProjectPath(abs, "/somewhere/else")
	if err != nil {
		t.Fatal(err)
	}
	if got != abs {
		t.Errorf("absolute: got %q, want %q", got, abs)
	}
}

// ---- Manager conflict resolution ----

func TestManager_SeedFromLongTerm_ProjectOverridesUser(t *testing.T) {
	dir := t.TempDir()

	userLT := NewLongTermMemory(filepath.Join(dir, "user.jsonl"))
	_ = userLT.AppendEntry(Entry{Key: "shared", Value: "user-value", Source: "user"})
	_ = userLT.AppendEntry(Entry{Key: "user_only", Value: "u", Source: "user"})

	projLT := NewLongTermMemory(filepath.Join(dir, "proj.jsonl"))
	_ = projLT.AppendEntry(Entry{Key: "shared", Value: "proj-value", Source: "user"})
	_ = projLT.AppendEntry(Entry{Key: "proj_only", Value: "p", Source: "user"})

	working := NewWorkingMemory()
	m := NewManager(working, userLT, projLT)
	if err := m.SeedFromLongTerm(); err != nil {
		t.Fatal(err)
	}

	// shared: project wins
	if e, ok := working.Recall("shared"); !ok || e.Value != "proj-value" {
		t.Errorf("shared: got %+v ok=%v, want proj-value", e, ok)
	}
	// user_only preserved
	if _, ok := working.Recall("user_only"); !ok {
		t.Error("user_only missing after seed")
	}
	// proj_only preserved
	if _, ok := working.Recall("proj_only"); !ok {
		t.Error("proj_only missing after seed")
	}
	// Total = 3
	if working.Size() != 3 {
		t.Errorf("working size: got %d, want 3", working.Size())
	}
}

func TestManager_FlushAtShutdown_HandlesNilLayers(t *testing.T) {
	working := NewWorkingMemory()
	m := NewManager(working, nil, nil)
	if err := m.FlushAtShutdown(); err != nil {
		t.Errorf("nil layers should not error: %v", err)
	}
}

// ---- formatEntry (used by skill) ----

func TestFormatEntry(t *testing.T) {
	e := Entry{Key: "k", Value: "v", Tags: []string{"a", "b"}}
	got := formatEntry(e)
	want := "k [a, b] = v"
	if got != want {
		t.Errorf("formatEntry: got %q, want %q", got, want)
	}
}
