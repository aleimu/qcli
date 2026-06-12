package memory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	memorypkg "github.com/example/qcli/internal/memory"
)

// makeManager is a test helper that wires up a Manager with
// both user-level and project-level long-term stores in a
// temporary directory. Returns the manager, the dir, and a
// cleanup that should be deferred by the caller (t.TempDir
// already handles this; we just return dir for assertions).
func makeManager(t *testing.T) (*memorypkg.Manager, string) {
	t.Helper()
	dir := t.TempDir()
	working := memorypkg.NewWorkingMemory()
	userLT := memorypkg.NewLongTermMemory(filepath.Join(dir, "user.jsonl"))
	projLT := memorypkg.NewLongTermMemory(filepath.Join(dir, "proj.jsonl"))
	if err := userLT.Load(nil); err != nil {
		t.Fatalf("userLT load: %v", err)
	}
	if err := projLT.Load(nil); err != nil {
		t.Fatalf("projLT load: %v", err)
	}
	return memorypkg.NewManager(working, userLT, projLT), dir
}

func TestSkill_Execute_RememberAndRecall(t *testing.T) {
	mgr, _ := makeManager(t)
	s := New(mgr)
	ctx := context.Background()

	// remember — should hit project layer (manager has both)
	out, err := s.Execute(ctx, `{"operation":"remember","key":"tabs","value":"用 tabs 缩进","tags":["style"]}`)
	if err != nil {
		t.Fatalf("remember: %v", err)
	}
	if !strings.Contains(out, `"tabs"`) || !strings.Contains(out, "project-level") {
		t.Errorf("remember output missing detail: %q", out)
	}

	// recall after remember: working wins (it has the value
	// already from the remember call)
	out, err = s.Execute(ctx, `{"operation":"recall","key":"tabs"}`)
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(out, "用 tabs 缩进") {
		t.Errorf("recall missing value: %q", out)
	}
	if !strings.Contains(out, "working") {
		t.Errorf("recall should report working layer: %q", out)
	}

	// Now seed a key ONLY in project long-term (bypassing
	// remember, which always populates working). Recall should
	// surface it from the project layer.
	projOnly := mgr.ProjectLongTerm()
	if err := projOnly.AppendEntry(memorypkg.Entry{Key: "proj_only", Value: "p-value", Source: "user"}); err != nil {
		t.Fatal(err)
	}
	out, err = s.Execute(ctx, `{"operation":"recall","key":"proj_only"}`)
	if err != nil {
		t.Fatalf("recall proj_only: %v", err)
	}
	if !strings.Contains(out, "p-value") {
		t.Errorf("recall proj_only missing value: %q", out)
	}
	if !strings.Contains(out, "project") {
		t.Errorf("recall proj_only should report project layer: %q", out)
	}

	// recall missing
	out, err = s.Execute(ctx, `{"operation":"recall","key":"nope"}`)
	if err != nil {
		t.Fatalf("recall missing: %v", err)
	}
	if !strings.Contains(out, "no entry") {
		t.Errorf("recall missing should report 'no entry': %q", out)
	}
}

func TestSkill_Execute_RememberWithoutProjectFallsBackToUser(t *testing.T) {
	dir := t.TempDir()
	working := memorypkg.NewWorkingMemory()
	userLT := memorypkg.NewLongTermMemory(filepath.Join(dir, "user.jsonl"))
	_ = userLT.Load(nil)
	// NO project layer
	mgr := memorypkg.NewManager(working, userLT, nil)
	s := New(mgr)
	ctx := context.Background()

	out, err := s.Execute(ctx, `{"operation":"remember","key":"k","value":"v"}`)
	if err != nil {
		t.Fatalf("remember: %v", err)
	}
	if !strings.Contains(out, "user-level") {
		t.Errorf("expected user-level fallback: %q", out)
	}
	// Confirm the write actually hit user layer
	if e, ok := userLT.Lookup("k"); !ok || e.Value != "v" {
		t.Errorf("userLT should have k=v, got %+v ok=%v", e, ok)
	}
}

func TestSkill_Execute_SearchAndList(t *testing.T) {
	mgr, _ := makeManager(t)
	s := New(mgr)
	ctx := context.Background()

	// Seed via remember
	for _, e := range []struct{ k, v string }{
		{"go_indent", "tabs"},
		{"py_indent", "4 spaces"},
		{"go_test", "go test ./..."},
	} {
		_, err := s.Execute(ctx, `{"operation":"remember","key":"`+e.k+`","value":"`+e.v+`"}`)
		if err != nil {
			t.Fatalf("seed %s: %v", e.k, err)
		}
	}

	// search by substring
	out, err := s.Execute(ctx, `{"operation":"search","query":"indent"}`)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if !strings.Contains(out, "go_indent") || !strings.Contains(out, "py_indent") {
		t.Errorf("search missed expected hits: %q", out)
	}
	if strings.Contains(out, "go_test") {
		t.Errorf("search returned non-matching entry: %q", out)
	}

	// search by tag (use the auto-applied tool:memory tag)
	out, err = s.Execute(ctx, `{"operation":"search","tags":["tool:memory"]}`)
	if err != nil {
		t.Fatalf("search tag: %v", err)
	}
	// All 3 entries were written with tool:memory, so all should match
	if !strings.Contains(out, "go_indent") || !strings.Contains(out, "py_indent") || !strings.Contains(out, "go_test") {
		t.Errorf("tag search missed: %q", out)
	}

	// list
	out, err = s.Execute(ctx, `{"operation":"list"}`)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out, "go_indent") {
		t.Errorf("list missing entries: %q", out)
	}
}

func TestSkill_Execute_Forget(t *testing.T) {
	mgr, _ := makeManager(t)
	s := New(mgr)
	ctx := context.Background()

	// Remember, then forget
	if _, err := s.Execute(ctx, `{"operation":"remember","key":"tmp","value":"x"}`); err != nil {
		t.Fatal(err)
	}
	out, err := s.Execute(ctx, `{"operation":"forget","key":"tmp"}`)
	if err != nil {
		t.Fatalf("forget: %v", err)
	}
	if !strings.Contains(out, "forgot") {
		t.Errorf("forget output: %q", out)
	}

	// After forget, recall misses
	out, err = s.Execute(ctx, `{"operation":"recall","key":"tmp"}`)
	if err != nil {
		t.Fatalf("recall after forget: %v", err)
	}
	if !strings.Contains(out, "no entry") {
		t.Errorf("recall after forget should miss: %q", out)
	}

	// Forget on missing key is OK
	out, err = s.Execute(ctx, `{"operation":"forget","key":"never_existed"}`)
	if err != nil {
		t.Errorf("forget missing should not error: %v", err)
	}
	if !strings.Contains(out, "nothing to forget") {
		t.Errorf("forget missing should report: %q", out)
	}
}

func TestSkill_Execute_ValidationErrors(t *testing.T) {
	mgr, _ := makeManager(t)
	s := New(mgr)
	ctx := context.Background()

	// Missing operation
	if _, err := s.Execute(ctx, `{}`); err == nil {
		t.Error("missing operation should error")
	}
	// Unknown operation
	if _, err := s.Execute(ctx, `{"operation":"explode"}`); err == nil {
		t.Error("unknown op should error")
	}
	// remember without key
	if _, err := s.Execute(ctx, `{"operation":"remember","value":"v"}`); err == nil {
		t.Error("remember without key should error")
	}
	// recall without key
	if _, err := s.Execute(ctx, `{"operation":"recall"}`); err == nil {
		t.Error("recall without key should error")
	}
	// forget without key
	if _, err := s.Execute(ctx, `{"operation":"forget"}`); err == nil {
		t.Error("forget without key should error")
	}
	// bad JSON
	if _, err := s.Execute(ctx, `not json`); err == nil {
		t.Error("bad JSON should error")
	}
}

func TestSkill_Execute_NilManager(t *testing.T) {
	s := New(nil)
	if _, err := s.Execute(context.Background(), `{"operation":"list"}`); err == nil {
		t.Error("nil manager should error")
	}
}

func TestSkill_ToolSchema(t *testing.T) {
	s := New(nil)
	schema := s.ToolSchema()
	if schema.Function.Name == "" {
		// ToolDefinition has a Function.Name field; the helper
		// (llm.NewFunctionTool) sets it. We just sanity check
		// it's non-empty.
		t.Error("schema Function.Name empty")
	}
	if schema.Function.Description == "" {
		t.Error("schema Function.Description empty")
	}
}
