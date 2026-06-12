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

// ----------------------------------------------------------------
// ReadOnly mode (PR2: sub-agent isolation).
//
// The subagent package constructs a read-only memory skill for
// child loops so writes do not leak to the parent's long-term
// JSONL. These three tests pin that contract:
//
//   - remember goes to working only
//   - forget removes from working only
//   - recall/search/list still see long-term (read-only is
//     write-only restricted)
// ----------------------------------------------------------------

func TestSkill_ReadOnly_RememberDoesNotTouchLongTerm(t *testing.T) {
	mgr, dir := makeManager(t)
	s := NewReadOnly(mgr)
	ctx := context.Background()

	// Pre-seed long-term with a sentinel value so we can prove
	// the sub-agent's remember did NOT overwrite it. We do this
	// via the working memory (long-term write goes through the
	// non-readonly skill path in a separate step). Actually,
	// for this test the simpler proof is: the long-term JSONL
	// files on disk are NOT modified.
	_ = dir

	out, err := s.Execute(ctx, `{"operation":"remember","key":"sub_k","value":"sub_v","tags":["t1"]}`)
	if err != nil {
		t.Fatalf("remember: %v", err)
	}
	// Output should signal read-only mode.
	if !strings.Contains(out, "read-only") {
		t.Errorf("output should mention read-only, got: %q", out)
	}
	// Working memory WAS updated.
	if _, ok := mgr.Working().Recall("sub_k"); !ok {
		t.Error("working memory was not updated by read-only remember")
	}
	// Project long-term is still empty (no AppendEntry was called).
	if mgr.ProjectLongTerm().Size() != 0 {
		t.Errorf("project long-term has %d entries, want 0 (read-only must not write)", mgr.ProjectLongTerm().Size())
	}
	if mgr.UserLongTerm().Size() != 0 {
		t.Errorf("user long-term has %d entries, want 0 (read-only must not write)", mgr.UserLongTerm().Size())
	}
}

func TestSkill_ReadOnly_ForgetDoesNotTouchLongTerm(t *testing.T) {
	mgr, _ := makeManager(t)
	// Pre-seed BOTH layers with the same key so we can verify
	// read-only forget leaves long-term alone but still drops
	// from working.
	if err := mgr.Working().Remember("shared", "v1", "test", "t"); err != nil {
		t.Fatalf("working seed: %v", err)
	}
	// Seed long-term directly (bypass skill so we are not
	// measuring the read-only flag in the seed step).
	if err := mgr.UserLongTerm().AppendEntry(memorypkg.Entry{
		Key: "shared", Value: "v1", Source: "test", Tags: []string{"t"},
	}); err != nil {
		t.Fatalf("userLT seed: %v", err)
	}

	s := NewReadOnly(mgr)
	out, err := s.Execute(context.Background(), `{"operation":"forget","key":"shared"}`)
	if err != nil {
		t.Fatalf("forget: %v", err)
	}
	if !strings.Contains(out, "read-only") {
		t.Errorf("output should mention read-only, got: %q", out)
	}
	// Working memory forgot it.
	if _, ok := mgr.Working().Recall("shared"); ok {
		t.Error("working memory still has 'shared' after read-only forget")
	}
	// Long-term still has it.
	if mgr.UserLongTerm().Size() != 1 {
		t.Errorf("user long-term size = %d, want 1 (read-only must not touch long-term)", mgr.UserLongTerm().Size())
	}
}

func TestSkill_ReadOnly_RecallStillReadsLongTerm(t *testing.T) {
	mgr, _ := makeManager(t)
	// Seed user-level long-term only (no working entry).
	if err := mgr.UserLongTerm().AppendEntry(memorypkg.Entry{
		Key: "indented_with", Value: "tabs", Source: "user", Tags: []string{"style"},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s := NewReadOnly(mgr)
	out, err := s.Execute(context.Background(), `{"operation":"recall","key":"indented_with"}`)
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	// Read-only must NOT block read access. The value should
	// come back from long-term.
	if !strings.Contains(out, "tabs") {
		t.Errorf("recall did not return long-term value, got: %q", out)
	}
	if !strings.Contains(out, "user") {
		t.Errorf("recall should label the source as 'user' (long-term), got: %q", out)
	}
}
