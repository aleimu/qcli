// Tests for Manager.MaybeCompact, Manager.PrepareForCall, and
// the failure-mode behaviors (summarizer error, summary
// bigger than original).
package qcontext

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/example/qcli/internal/llm"
)

// stubSummarizer is a test Summarizer. It returns a fixed
// string and records how many times it was called.
type stubSummarizer struct {
	calls   int
	summary string
	err     error
}

func (s *stubSummarizer) Summarize(_ context.Context, msgs []llm.Message) (string, error) {
	s.calls++
	if s.err != nil {
		return "", s.err
	}
	if s.summary != "" {
		return s.summary, nil
	}
	// Default: return a short, plausible summary that
	// includes the number of messages we were asked to
	// compress.
	return "summary of " + strings.Repeat("x", 30) + " (" + itoaForTest(len(msgs)) + " msgs)", nil
}

// itoaForTest is a tiny local int->string helper so the
// test file does not pull strconv just for one site.
func itoaForTest(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// makeBigHistory builds a message list whose token count is
// well over the policy threshold. The exact number of
// messages does not matter; what matters is that
// EstimateTokens() > MaxTokens * threshold.
func makeBigHistory(n int) []llm.Message {
	msgs := make([]llm.Message, 0, n)
	for i := 0; i < n; i++ {
		// 800 chars per message, mostly Latin.
		body := strings.Repeat("a", 800)
		msgs = append(msgs, llm.Message{
			Role:    "user",
			Content: "msg " + itoaForTest(i) + " " + body,
		})
	}
	return msgs
}

// ----------------------------------------------------------------
// MaybeCompact
// ----------------------------------------------------------------

// 9. Under threshold: no compaction, no summarizer call.
func TestManager_UnderThreshold_NoCompact(t *testing.T) {
	mgr := NewManager(Policy{MaxTokens: 100000, CompactThreshold: 0.75, KeepRecentMessages: 2})
	sum := &stubSummarizer{}
	// Small history (well under 75K tokens).
	msgs := []llm.Message{{Role: "user", Content: "hi"}}
	out, changed, err := mgr.MaybeCompact(context.Background(), msgs, sum)
	if err != nil {
		t.Fatalf("MaybeCompact: %v", err)
	}
	if changed {
		t.Errorf("changed = true, want false (under threshold)")
	}
	if len(out) != len(msgs) {
		t.Errorf("out len = %d, want %d (unchanged)", len(out), len(msgs))
	}
	if sum.calls != 0 {
		t.Errorf("summarizer called %d times, want 0", sum.calls)
	}
}

// 10. Over threshold: compacts, summarizer runs, slice shrinks.
func TestManager_OverThreshold_Compacts(t *testing.T) {
	mgr := NewManager(Policy{
		MaxTokens:          200, // small to trigger easily
		CompactThreshold:   0.5,
		KeepRecentMessages: 2,
	})
	sum := &stubSummarizer{summary: "compacted"}
	// 20 messages * 800 chars = 16K chars. Way over 100-token
	// threshold. After compact: 1 summary + 2 recent = 3.
	msgs := makeBigHistory(20)
	out, changed, err := mgr.MaybeCompact(context.Background(), msgs, sum)
	if err != nil {
		t.Fatalf("MaybeCompact: %v", err)
	}
	if !changed {
		t.Error("changed = false, want true (over threshold)")
	}
	if len(out) != 1+2 {
		t.Errorf("out len = %d, want 3 (1 summary + 2 recent)", len(out))
	}
	if out[0].Role != "system" {
		t.Errorf("first msg role = %q, want 'system'", out[0].Role)
	}
	if !strings.Contains(out[0].Content, "compacted") {
		t.Errorf("summary not embedded: %q", out[0].Content)
	}
	if sum.calls != 1 {
		t.Errorf("summarizer called %d times, want 1", sum.calls)
	}
}

// 11. Keep-recent is respected: last N messages preserved verbatim.
func TestManager_Compact_KeepsRecentN(t *testing.T) {
	keep := 3
	mgr := NewManager(Policy{
		MaxTokens:          200,
		CompactThreshold:   0.5,
		KeepRecentMessages: keep,
	})
	sum := &stubSummarizer{summary: "s"}
	msgs := makeBigHistory(10)
	out, _, err := mgr.MaybeCompact(context.Background(), msgs, sum)
	if err != nil {
		t.Fatalf("MaybeCompact: %v", err)
	}
	// 1 summary + 3 recent = 4.
	if len(out) != 4 {
		t.Fatalf("out len = %d, want 4", len(out))
	}
	// The trailing 3 should be the last 3 of the original
	// 10 (indices 7, 8, 9). Verify by content.
	for i := 0; i < keep; i++ {
		origIdx := len(msgs) - keep + i
		want := msgs[origIdx].Content
		got := out[1+i].Content
		if got != want {
			t.Errorf("recent[%d] (orig idx %d) = %q, want %q", i, origIdx, got, want)
		}
	}
}

// 12. Summarizer error: original returned, error reported.
func TestManager_Compact_SummarizerError(t *testing.T) {
	mgr := NewManager(Policy{MaxTokens: 200, CompactThreshold: 0.5, KeepRecentMessages: 2})
	sum := &stubSummarizer{err: errors.New("LLM down")}
	msgs := makeBigHistory(20)
	out, changed, err := mgr.MaybeCompact(context.Background(), msgs, sum)
	if err == nil {
		t.Fatal("expected error from summarizer, got nil")
	}
	if !strings.Contains(err.Error(), "LLM down") {
		t.Errorf("error = %v, want it to wrap 'LLM down'", err)
	}
	if changed {
		t.Error("changed = true, want false (error path returns original)")
	}
	if len(out) != len(msgs) {
		t.Errorf("out len = %d, want %d (original)", len(out), len(msgs))
	}
}

// 13. Summary bigger than original: original kept, no
//     compaction. The user gets a smaller window but
//     still has the full content.
func TestManager_Compact_FailurePreservesOriginal(t *testing.T) {
	mgr := NewManager(Policy{MaxTokens: 200, CompactThreshold: 0.5, KeepRecentMessages: 2})
	// A summary that is LARGER than the original. Each
	// original message is ~800 chars (200 tokens); the
	// summary is 100K chars (25K tokens) which is bigger
	// than the whole original payload. We want
	// MaybeCompact to detect that and refuse to apply.
	sum := &stubSummarizer{summary: strings.Repeat("Z", 100000)}
	msgs := makeBigHistory(20) // 20 * ~200 = 4000 tokens
	out, changed, err := mgr.MaybeCompact(context.Background(), msgs, sum)
	if err != nil {
		t.Fatalf("MaybeCompact: %v", err)
	}
	if changed {
		t.Error("changed = true, want false (summary was larger than original)")
	}
	if len(out) != len(msgs) {
		t.Errorf("out len = %d, want %d (original preserved)", len(out), len(msgs))
	}
}

// 14. Summarizer is nil: no-op (defensive).
func TestManager_Compact_NilSummarizer(t *testing.T) {
	mgr := NewManager(Policy{MaxTokens: 200, CompactThreshold: 0.5, KeepRecentMessages: 2})
	msgs := makeBigHistory(20)
	out, changed, err := mgr.MaybeCompact(context.Background(), msgs, nil)
	if err != nil {
		t.Errorf("nil summarizer: %v", err)
	}
	if changed || len(out) != len(msgs) {
		t.Errorf("nil summarizer should be no-op, got changed=%v len=%d", changed, len(out))
	}
}

// 15. Too few older messages (< 4): no-op even when over threshold.
func TestManager_Compact_TooFewOlderMessages(t *testing.T) {
	mgr := NewManager(Policy{
		MaxTokens:          50, // very small to trigger
		CompactThreshold:   0.1,
		KeepRecentMessages: 0,
	})
	sum := &stubSummarizer{summary: "should not be called"}
	// 3 large messages. boundary = 3 - 0 = 3. The "fewer
	// than 4 older messages" guard fires.
	msgs := []llm.Message{
		{Role: "user", Content: strings.Repeat("a", 1000)},
		{Role: "assistant", Content: strings.Repeat("b", 1000)},
		{Role: "user", Content: strings.Repeat("c", 1000)},
	}
	out, changed, err := mgr.MaybeCompact(context.Background(), msgs, sum)
	if err != nil {
		t.Fatalf("MaybeCompact: %v", err)
	}
	if changed {
		t.Error("changed = true, want false (too few older messages)")
	}
	if sum.calls != 0 {
		t.Errorf("summarizer called %d times, want 0", sum.calls)
	}
	if len(out) != len(msgs) {
		t.Errorf("out len = %d, want %d (unchanged)", len(out), len(msgs))
	}
}

// ----------------------------------------------------------------
// PrepareForCall (combined entry point)
// ----------------------------------------------------------------

// 16. Pruning only (no compaction): tool result is huge, but
//     the policy is set so we never compact.
func TestPrepareForCall_PrunesWithoutCompacting(t *testing.T) {
	mgr := NewManager(Policy{
		MaxTokens:           100000, // huge so we never compact
		CompactThreshold:    0.99,
		KeepRecentMessages:  2,
		ToolResultKeepChars: 50,
	})
	sum := &stubSummarizer{summary: "should not be called"}
	huge := strings.Repeat("X", 500)
	msgs := []llm.Message{
		{Role: "tool", Content: huge},
		{Role: "user", Content: "thanks"},
	}
	out, changed, err := mgr.PrepareForCall(context.Background(), msgs, sum)
	if err != nil {
		t.Fatalf("PrepareForCall: %v", err)
	}
	if !changed {
		t.Error("changed = false, want true (pruning should mark change)")
	}
	if len(out[0].Content) >= len(huge) {
		t.Error("pruning did not reduce tool result size")
	}
	if sum.calls != 0 {
		t.Errorf("summarizer called %d times, want 0 (prune-only path)", sum.calls)
	}
}

// 17. NewManager applies defaults to zero fields.
func TestNewManager_AppliesDefaults(t *testing.T) {
	mgr := NewManager(Policy{}) // all zero
	pol := mgr.Policy()
	if pol.MaxTokens != DefaultPolicy.MaxTokens {
		t.Errorf("MaxTokens = %d, want default %d", pol.MaxTokens, DefaultPolicy.MaxTokens)
	}
	if pol.CompactThreshold != DefaultPolicy.CompactThreshold {
		t.Errorf("CompactThreshold = %f, want default %f", pol.CompactThreshold, DefaultPolicy.CompactThreshold)
	}
	if pol.KeepRecentMessages != DefaultPolicy.KeepRecentMessages {
		t.Errorf("KeepRecentMessages = %d, want default %d", pol.KeepRecentMessages, DefaultPolicy.KeepRecentMessages)
	}
	// ToolResultKeepChars default is NOT applied (0 is
	// the legitimate "disabled" signal).
	if pol.ToolResultKeepChars != 0 {
		t.Errorf("ToolResultKeepChars = %d, want 0 (not defaulted)", pol.ToolResultKeepChars)
	}
}

// 18. FormatPolicy is non-empty.
func TestManager_FormatPolicy(t *testing.T) {
	mgr := NewManager(Policy{MaxTokens: 1000, CompactThreshold: 0.5, KeepRecentMessages: 2, ToolResultKeepChars: 100})
	got := mgr.FormatPolicy()
	if got == "" {
		t.Error("FormatPolicy returned empty string")
	}
	if !strings.Contains(got, "max=1000") {
		t.Errorf("FormatPolicy = %q, want it to contain 'max=1000'", got)
	}
}
