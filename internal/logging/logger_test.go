// Logging tests. Two cases per PR2 of doc/PLAN.md:
//   1. Concurrent writes do not race (-race flag will surface any data race)
//   2. append=true keeps prior content; append=false truncates first
package logging

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestLogger_ConcurrentWriteNoRace exercises the mutex around l.log under -race.
// Without the existing mu.Lock the race detector would flag this immediately.
// We deliberately call log() from many goroutines and assert that the file
// ends up with the expected number of complete lines (i.e. no torn writes).
func TestLogger_ConcurrentWriteNoRace(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "concurrent.log")

	l := New(DEBUG)
	if err := l.InitFileLog(logPath, false); err != nil {
		t.Fatalf("InitFileLog: %v", err)
	}
	defer l.Close() // release the file handle so t.TempDir() can clean up

	const goroutines = 20
	const perG = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				l.Info("RACE", "line")
			}
		}(g)
	}
	wg.Wait()

	// Read file and count lines. We don't assert a strict number because
	// log() filters by level (DEBUG < l.level) — INFO always passes, so we
	// should see exactly goroutines*perG complete lines. Any torn write
	// would show up as a malformed line or fewer entries.
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	want := goroutines * perG
	if len(lines) != want {
		t.Fatalf("got %d lines, want %d (torn write or level filter bug?)", len(lines), want)
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, "[") || !strings.Contains(line, "[INFO ]") {
			t.Errorf("line %d malformed: %q", i, line)
		}
	}
}

// TestLogger_FileAppendVsOverwrite verifies the two init modes:
//   - append=true preserves prior content
//   - append=false truncates the file before writing new content
func TestLogger_FileAppendVsOverwrite(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "append-overwrite.log")

	// --- Round 1: append=false, write "first" ---
	l := New(INFO)
	if err := l.InitFileLog(logPath, false); err != nil {
		t.Fatalf("InitFileLog(append=false): %v", err)
	}
	defer l.Close()
	l.Info("R1", "first")

	// --- Round 2: append=true, write "second" (and a third call) ---
	if err := l.InitFileLog(logPath, true); err != nil {
		t.Fatalf("InitFileLog(append=true): %v", err)
	}
	l.Info("R2", "second")
	l.Info("R2", "third")

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "first") {
		t.Errorf("append=true should have kept %q, got:\n%s", "first", content)
	}
	if !strings.Contains(content, "second") || !strings.Contains(content, "third") {
		t.Errorf("missing new lines, got:\n%s", content)
	}

	// --- Round 3: append=false, write "fourth" — prior content should be gone ---
	if err := l.InitFileLog(logPath, false); err != nil {
		t.Fatalf("InitFileLog(append=false again): %v", err)
	}
	l.Info("R3", "fourth")

	data, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	content = string(data)
	if strings.Contains(content, "first") || strings.Contains(content, "second") || strings.Contains(content, "third") {
		t.Errorf("append=false should have truncated prior content, got:\n%s", content)
	}
	if !strings.Contains(content, "fourth") {
		t.Errorf("missing new 'fourth' line, got:\n%s", content)
	}
}
