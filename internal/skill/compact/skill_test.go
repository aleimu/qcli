// Tests for the compact skill. Each test exercises one
// scope (all / recent / tool_results) plus a few error
// paths. The manager / prune unit tests live in
// internal/context/manager_test.go — here we only verify
// the skill's wiring to the manager and the loop.
package compact

import (
	"context"
	"strings"
	"testing"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/llm"
	qcontext "github.com/example/qcli/internal/context"
)

// fakeAdapter satisfies llm.Adapter with no LLM call at all
// (the compact skill's summarizer is a stub). We do not
// need the adapter for these tests, but Loop construction
// requires one.
type fakeAdapter struct{}

func (f *fakeAdapter) Name() string { return "fake" }
func (f *fakeAdapter) NonStreaming(_ context.Context, _ []llm.Message, _ []llm.ToolDefinition) ([]llm.ToolCall, string, error) {
	return nil, "", nil
}
func (f *fakeAdapter) Stream(_ context.Context, _ []llm.Message, _ []llm.ToolDefinition) (<-chan llm.Chunk, context.CancelFunc, error) {
	ch := make(chan llm.Chunk)
	close(ch)
	return ch, func() {}, nil
}

// stubSummarizer records calls and returns a fixed summary.
// This is what the compact skill's "all" / "recent" paths
// use to compress the older history.
type stubSummarizer struct {
	calls   int
	summary string
}

func (s *stubSummarizer) Summarize(_ context.Context, msgs []llm.Message) (string, error) {
	s.calls++
	return s.summary, nil
}

// freshLoop wires a Loop with a small seeded history so the
// skill has something to operate on.
func freshLoop(t *testing.T, seedMsgs []llm.Message) (*agent.Loop, *qcontext.Manager, *stubSummarizer) {
	t.Helper()
	loop := agent.NewLoop(&fakeAdapter{}, nil)
	for _, m := range seedMsgs {
		loop.AddMessage(m.Role, m.Content)
	}
	mgr := qcontext.NewManager(qcontext.Policy{
		MaxTokens:           200, // small so compact kicks in easily
		CompactThreshold:    0.5,
		KeepRecentMessages:  2,
		ToolResultKeepChars: 50,
	})
	sum := &stubSummarizer{summary: "stub summary"}
	return loop, mgr, sum
}

// ----------------------------------------------------------------
// 1. scope="all": prunes + compacts, summarizer runs once.
// ----------------------------------------------------------------
func TestSkill_Compact_AllScope(t *testing.T) {
	// Seed with 20 big messages (>> 100 token threshold)
	// plus a few recent short ones.
	seed := make([]llm.Message, 0, 25)
	for i := 0; i < 20; i++ {
		seed = append(seed, llm.Message{
			Role:    "user",
			Content: strings.Repeat("a", 800), // 200 tokens
		})
	}
	// 5 recent short messages (these are the "keep_recent" tail).
	for i := 0; i < 5; i++ {
		seed = append(seed, llm.Message{
			Role:    "user",
			Content: "short",
		})
	}
	loop, mgr, sum := freshLoop(t, seed)
	before := len(loop.History())
	s := New(loop, mgr, sum)

	out, err := s.Execute(context.Background(), `{"scope":"all"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if sum.calls != 1 {
		t.Errorf("summarizer called %d times, want 1", sum.calls)
	}
	if !strings.Contains(out, "→") {
		t.Errorf("output should report token delta, got: %q", out)
	}
	after := len(loop.History())
	if after >= before {
		t.Errorf("history did not shrink: %d -> %d", before, after)
	}
}

// ----------------------------------------------------------------
// 2. scope="tool_results": prune only, no LLM call.
// ----------------------------------------------------------------
func TestSkill_Compact_ToolResultsScope(t *testing.T) {
	// Seed: one huge tool result + a few normal messages.
	big := strings.Repeat("X", 1000) // 1000 chars
	seed := []llm.Message{
		{Role: "tool", Content: big},
		{Role: "user", Content: "thanks"},
	}
	loop, mgr, sum := freshLoop(t, seed)
	s := New(loop, mgr, sum)

	out, err := s.Execute(context.Background(), `{"scope":"tool_results"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// tool_results does NOT call the summarizer.
	if sum.calls != 0 {
		t.Errorf("summarizer called %d times in tool_results scope, want 0", sum.calls)
	}
	if !strings.Contains(out, "pruned") {
		t.Errorf("output = %q, want it to mention 'pruned'", out)
	}
	// The tool result was actually shortened.
	if got := loop.History()[0].Content; len(got) >= len(big) {
		t.Errorf("tool result not pruned: %d chars remaining", len(got))
	}
}

// ----------------------------------------------------------------
// 3. scope="recent": honors the keep_recent override.
// ----------------------------------------------------------------
func TestSkill_Compact_RecentScope_HonorsOverride(t *testing.T) {
	// 20 big messages + 5 short = 25 total. With keep_recent=10
	// we should compact the first 15 and keep 10.
	seed := make([]llm.Message, 0, 25)
	for i := 0; i < 20; i++ {
		seed = append(seed, llm.Message{
			Role:    "user",
			Content: strings.Repeat("a", 800),
		})
	}
	for i := 0; i < 5; i++ {
		seed = append(seed, llm.Message{Role: "user", Content: "short"})
	}
	loop, mgr, sum := freshLoop(t, seed)
	s := New(loop, mgr, sum)

	_, err := s.Execute(context.Background(), `{"scope":"recent","keep_recent":10}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if sum.calls != 1 {
		t.Errorf("summarizer called %d times, want 1", sum.calls)
	}
	// 1 summary + 10 recent = 11 messages.
	got := len(loop.History())
	if got != 1+10 {
		t.Errorf("history len = %d, want 11 (1 summary + 10 recent)", got)
	}
}

// ----------------------------------------------------------------
// 4. Default scope: empty input -> "all".
// ----------------------------------------------------------------
func TestSkill_Compact_DefaultScope(t *testing.T) {
	// 20 big messages — over threshold.
	seed := make([]llm.Message, 20)
	for i := range seed {
		seed[i] = llm.Message{Role: "user", Content: strings.Repeat("a", 800)}
	}
	loop, mgr, sum := freshLoop(t, seed)
	s := New(loop, mgr, sum)

	// Empty input means "default = all".
	out, err := s.Execute(context.Background(), "")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if sum.calls != 1 {
		t.Errorf("summarizer called %d times, want 1 (default scope is 'all')", sum.calls)
	}
	if !strings.Contains(out, "→") {
		t.Errorf("output = %q, want token-delta report", out)
	}
}

// ----------------------------------------------------------------
// 5. Under threshold: "no-op" report, no summarizer call.
// ----------------------------------------------------------------
func TestSkill_Compact_UnderThreshold_NoOp(t *testing.T) {
	// Tiny history, well under threshold.
	seed := []llm.Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "hello"},
	}
	loop, mgr, sum := freshLoop(t, seed)
	s := New(loop, mgr, sum)

	out, err := s.Execute(context.Background(), `{"scope":"all"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if sum.calls != 0 {
		t.Errorf("summarizer called %d times, want 0 (under threshold)", sum.calls)
	}
	if !strings.Contains(out, "nothing to do") {
		t.Errorf("output = %q, want 'nothing to do'", out)
	}
}

// ----------------------------------------------------------------
// 6. Invalid scope: clear error.
// ----------------------------------------------------------------
func TestSkill_Compact_InvalidScope(t *testing.T) {
	loop, mgr, sum := freshLoop(t, nil)
	s := New(loop, mgr, sum)
	_, err := s.Execute(context.Background(), `{"scope":"wizard"}`)
	if err == nil {
		t.Fatal("expected error for unknown scope")
	}
	if !strings.Contains(err.Error(), "wizard") {
		t.Errorf("error = %q, want it to mention 'wizard'", err.Error())
	}
}

// ----------------------------------------------------------------
// 7. scope="recent" with keep_recent < 1: clear error.
// ----------------------------------------------------------------
func TestSkill_Compact_Recent_RejectsKeepRecentZero(t *testing.T) {
	loop, mgr, sum := freshLoop(t, nil)
	s := New(loop, mgr, sum)
	_, err := s.Execute(context.Background(), `{"scope":"recent","keep_recent":0}`)
	if err == nil {
		t.Fatal("expected error for keep_recent=0")
	}
	if !strings.Contains(err.Error(), "keep_recent") {
		t.Errorf("error = %q, want mention of 'keep_recent'", err.Error())
	}
}

// ----------------------------------------------------------------
// 8. Invalid JSON: clear error.
// ----------------------------------------------------------------
func TestSkill_Compact_InvalidJSON(t *testing.T) {
	loop, mgr, sum := freshLoop(t, nil)
	s := New(loop, mgr, sum)
	_, err := s.Execute(context.Background(), `{not json}`)
	if err == nil {
		t.Fatal("expected JSON error")
	}
	if !strings.Contains(err.Error(), "JSON") {
		t.Errorf("error = %q, want mention of 'JSON'", err.Error())
	}
}

// ----------------------------------------------------------------
// 9. Nil loop / nil mgr: clear error.
// ----------------------------------------------------------------
func TestSkill_Compact_NilWiring(t *testing.T) {
	// Nil mgr
	s := New(&agent.Loop{}, nil, &stubSummarizer{})
	_, err := s.Execute(context.Background(), `{"scope":"tool_results"}`)
	if err == nil {
		t.Error("expected error for nil mgr")
	}
	// Nil loop (would need a Loop{} but with a real wiring
	// we exercise the field-zero case). Skip: covered by
	// the check at the top of Execute.
}

// ----------------------------------------------------------------
// 10. Nil summarizer + non-tool_results scope: clear error.
// ----------------------------------------------------------------
func TestSkill_Compact_NilSummarizer_AllScope_Errors(t *testing.T) {
	loop, mgr, _ := freshLoop(t, []llm.Message{
		{Role: "user", Content: "x"},
	})
	s := New(loop, mgr, nil) // summarizer is nil
	_, err := s.Execute(context.Background(), `{"scope":"all"}`)
	if err == nil {
		t.Error("expected error: scope='all' requires a summarizer")
	}
	if !strings.Contains(err.Error(), "summarizer") {
		t.Errorf("error = %q, want mention of 'summarizer'", err.Error())
	}
}

// ----------------------------------------------------------------
// 11. Nil summarizer + tool_results scope: works (no LLM needed).
// ----------------------------------------------------------------
func TestSkill_Compact_NilSummarizer_ToolResults_Works(t *testing.T) {
	loop, mgr, _ := freshLoop(t, []llm.Message{
		{Role: "tool", Content: strings.Repeat("Y", 1000)},
		{Role: "user", Content: "ok"},
	})
	s := New(loop, mgr, nil)
	out, err := s.Execute(context.Background(), `{"scope":"tool_results"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "pruned") {
		t.Errorf("output = %q, want 'pruned'", out)
	}
}

// ----------------------------------------------------------------
// 12. ToolSchema sanity: name + description non-empty.
// ----------------------------------------------------------------
func TestSkill_Compact_ToolSchema(t *testing.T) {
	s := New(&agent.Loop{}, qcontext.NewManager(qcontext.Policy{}), &stubSummarizer{})
	schema := s.ToolSchema()
	if schema.Function.Name != "compact" {
		t.Errorf("schema name = %q, want 'compact'", schema.Function.Name)
	}
	if schema.Function.Description == "" {
		t.Error("schema description is empty")
	}
	// scope field should be an enum with the three scopes.
	params, _ := schema.Function.Parameters.(map[string]any)
	props, _ := params["properties"].(map[string]any)
	scope, _ := props["scope"].(map[string]any)
	enum, _ := scope["enum"].([]string)
	if len(enum) != 3 {
		t.Errorf("scope enum = %v, want 3 entries", enum)
	}
}
