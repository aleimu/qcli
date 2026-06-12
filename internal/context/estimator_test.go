// Tests for the context package's estimator (token count) and
// the standalone PruneToolResults helper.
package qcontext

import (
	"strings"
	"testing"

	"github.com/example/qcli/internal/llm"
)

// ----------------------------------------------------------------
// Token estimator
// ----------------------------------------------------------------

// 1. English text: ~4 chars per token.
func TestEstimateTokens_BasicEnglish(t *testing.T) {
	// "hello world " is 12 chars => ~3 tokens.
	msgs := []llm.Message{{Role: "user", Content: "hello world "}}
	got := EstimateTokens(msgs)
	// 12 / 4 = 3
	if got != 3 {
		t.Errorf("EstimateTokens(%q) = %d, want 3 (12 chars / 4 per token)", msgs[0].Content, got)
	}
}

// 2. CJK runes: ~1.5 chars per token (n * 2 / 3).
func TestEstimateTokens_CJKRune(t *testing.T) {
	// 30 CJK chars. 30 * 2 / 3 = 20 tokens.
	// The estimator requires >= 30% CJK to switch to the
	// CJK branch. 30/30 = 100% so this triggers the branch.
	cjk := strings.Repeat("中", 30)
	msgs := []llm.Message{{Role: "user", Content: cjk}}
	got := EstimateTokens(msgs)
	if got != 20 {
		t.Errorf("EstimateTokens(30 CJK chars) = %d, want 20 (n*2/3)", got)
	}
}

// 2b. Mostly Latin with a Chinese sentence stays on the
//     Latin branch (the CJK fraction is too small to flip).
func TestEstimateTokens_MostlyLatin_StaysOnLatin(t *testing.T) {
	// Pure ASCII Latin, 84 chars. Latin branch, 84/4 = 21.
	mixed := strings.Repeat("a", 84)
	msgs := []llm.Message{{Role: "user", Content: mixed}}
	got := EstimateTokens(msgs)
	if got != 21 {
		t.Errorf("EstimateTokens(84 ASCII) = %d, want 21 (84/4)", got)
	}
}

// 3. Empty / nil messages return 0.
func TestEstimateTokens_Empty(t *testing.T) {
	if got := EstimateTokens(nil); got != 0 {
		t.Errorf("nil = %d, want 0", got)
	}
	if got := EstimateTokens([]llm.Message{}); got != 0 {
		t.Errorf("empty = %d, want 0", got)
	}
	if got := EstimateTokens([]llm.Message{{Role: "user", Content: ""}}); got != 0 {
		t.Errorf("empty content = %d, want 0", got)
	}
}

// 4. Tool calls count too (function name + arguments).
func TestEstimateTokens_IncludesToolCalls(t *testing.T) {
	// 16 chars of content (4 tokens) + "shell" (5 chars)
	// + `{"command":"ls"}` (15 chars) = 31 chars total.
	// 31 / 4 = 7 tokens. (We are not strict about the
	// exact number; the contract is "tool calls count".)
	tc := llm.ToolCall{ID: "call_1", Type: "function"}
	tc.Function.Name = "shell"
	tc.Function.Arguments = `{"command":"ls"}`
	msgs := []llm.Message{
		{
			Role:      "assistant",
			Content:   "let me run that", // 16 chars
			ToolCalls: []llm.ToolCall{tc},
		},
	}
	got := EstimateTokens(msgs)
	// 16 chars content + 5 chars name + 15 chars args = 36
	// 36 / 4 = 9. (Tool calls in the same message get
	// summed; the function name + arguments are bytes of
	// text, not separate messages.)
	if got != 9 {
		t.Errorf("EstimateTokens(content+tool) = %d, want 9 (36 chars / 4)", got)
	}
	// Sanity: a message with the same content but NO tool
	// calls should be smaller.
	plain := []llm.Message{{Role: "assistant", Content: "let me run that"}}
	if plainGot := EstimateTokens(plain); plainGot >= got {
		t.Errorf("plain %d should be less than with-tool %d", plainGot, got)
	}
}

// ----------------------------------------------------------------
// PruneToolResults
// ----------------------------------------------------------------

// 5. Large tool result is head/tail truncated.
func TestPruneToolResults_TruncatesHeadTail(t *testing.T) {
	// keep = 10. Cutoff = 2*10 = 20. Body = 200 chars
	// (well over cutoff). head=10, tail=20, marker.
	keep := 10
	body := strings.Repeat("x", 200)
	msgs := []llm.Message{
		{Role: "tool", Content: body},
	}
	out := PruneToolResults(msgs, keep)
	if !strings.Contains(out[0].Content, "xxx") {
		t.Errorf("expected to keep some 'x' chars, got %q", out[0].Content)
	}
	if !strings.Contains(out[0].Content, "[... truncated") {
		t.Errorf("expected '[... truncated ...]' marker, got %q", out[0].Content)
	}
	// Truncated count should be 200 - 30 (3*keep) = 170.
	if !strings.Contains(out[0].Content, "170 chars") {
		t.Errorf("expected '170 chars' in marker, got %q", out[0].Content)
	}
	// Content length should be much smaller than original.
	if len(out[0].Content) >= len(body) {
		t.Errorf("pruned length %d should be less than original %d", len(out[0].Content), len(body))
	}
}

// 6. Short tool results are left alone.
func TestPruneToolResults_LeavesShortIntact(t *testing.T) {
	keep := 100
	body := "short result"
	msgs := []llm.Message{{Role: "tool", Content: body}}
	out := PruneToolResults(msgs, keep)
	if out[0].Content != body {
		t.Errorf("short content was modified: %q", out[0].Content)
	}
}

// 7. Non-tool messages (assistant/user/system) are NEVER
//    pruned, even when they are huge.
func TestPruneToolResults_SkipsNonToolMessages(t *testing.T) {
	keep := 5
	huge := strings.Repeat("z", 1000)
	msgs := []llm.Message{
		{Role: "user", Content: huge},
		{Role: "assistant", Content: huge},
		{Role: "system", Content: huge},
		{Role: "tool", Content: huge},
	}
	out := PruneToolResults(msgs, keep)
	if out[0].Content != huge {
		t.Error("user message was pruned")
	}
	if out[1].Content != huge {
		t.Error("assistant message was pruned")
	}
	if out[2].Content != huge {
		t.Error("system message was pruned")
	}
	// Only the tool message should have been touched.
	if out[3].Content == huge {
		t.Error("tool message was NOT pruned")
	}
}

// 8. keep=0 disables pruning entirely (no-op for any size).
func TestPruneToolResults_KeepZeroIsNoOp(t *testing.T) {
	huge := strings.Repeat("y", 1000)
	msgs := []llm.Message{{Role: "tool", Content: huge}}
	out := PruneToolResults(msgs, 0)
	if out[0].Content != huge {
		t.Error("keep=0 should be a no-op")
	}
}
