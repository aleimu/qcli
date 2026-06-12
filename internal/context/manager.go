package qcontext

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/example/qcli/internal/llm"
)

// Summarizer compresses a slice of messages into a single
// human-readable summary string. Implementations are typically
// a thin LLM call (see LLMSummarizer in summarizer.go), but
// tests use a canned "echo the first 50 chars" stub.
//
// The contract:
//   - Returned string is rendered as a system message in the
//     compacted history ("## Earlier context (summarized at
//     <ts>): <summary>"). Implementations should keep it
//     terse — the compact skill is the one place where
//     shorter is better.
//   - Returning an error tells the Manager to ABORT the
//     compaction (return the original messages unchanged).
//     A summary that is BIGGER than the original is also
//     considered an error and is treated the same way.
type Summarizer interface {
	Summarize(ctx context.Context, messages []llm.Message) (string, error)
}

// Manager is the loop's companion for "is the context window
// full yet, and if so, what do we drop?". The manager does
// not OWN the message history — that lives on the Loop —
// it just operates on whatever slice it is handed.
//
// Construct via NewManager(cfg.Policy) so the zero-value
// fields pick up the package defaults. Methods on a nil
// Manager are safe (no-op + return original messages) so
// test code that builds a Loop without a context manager
// does not need to special-case it.
type Manager struct {
	policy Policy
}

// NewManager builds a manager. Any zero field in p is
// replaced with the corresponding DefaultPolicy value. This
// is why a Manager can be built from a freshly-loaded
// config.yaml that has no `context:` block at all.
func NewManager(p Policy) *Manager {
	if p.MaxTokens <= 0 {
		p.MaxTokens = DefaultPolicy.MaxTokens
	}
	if p.CompactThreshold <= 0 {
		p.CompactThreshold = DefaultPolicy.CompactThreshold
	}
	if p.KeepRecentMessages <= 0 {
		p.KeepRecentMessages = DefaultPolicy.KeepRecentMessages
	}
	// ToolResultKeepChars = 0 is a legitimate "disable
	// pruning" signal, so we do NOT default it here. The
	// pruning method checks for zero and skips.
	return &Manager{policy: p}
}

// Policy returns a copy of the policy this manager was
// built with (useful for tests and for the TUI to display
// the active settings).
func (m *Manager) Policy() Policy {
	if m == nil {
		return Policy{}
	}
	return m.policy
}

// PruneToolResults walks messages and, for every role=tool
// entry whose Content is longer than 2*keep characters,
// replaces the middle with a "[... truncated ...]" marker.
// The head keeps the first keep chars (1/3 of the original
// total kept) and the tail keeps the last 2*keep chars (2/3
// of the kept total). The split is intentional: tool output
// almost always puts "what happened" (errors, final state,
// totals) at the end.
//
// We do not prune user/assistant/system messages — those
// are human-written and may carry meaning throughout.
//
// If keep is 0 the call is a no-op (lets the user turn
// pruning off without recompiling).
//
// Returns a fresh slice (callers can detect "nothing was
// pruned" with sameContent). We do NOT mutate the input
// in place because callers (PrepareForCall, compact skill)
// need to know whether anything actually changed, and
// aliasing the input slice makes that comparison
// unreliable. The copy is shallow on the Message struct
// level but each touched message gets a brand-new
// Content string.
func PruneToolResults(messages []llm.Message, keep int) []llm.Message {
	if keep <= 0 {
		return messages
	}
	// Cutoff = 2 * keep. Below that, the original is at
	// most 2x the cap, so head+tail would not save anything
	// anyway. Above that, we get meaningful savings.
	cutoff := 2 * keep
	changed := false
	out := make([]llm.Message, len(messages))
	for i, m := range messages {
		out[i] = m
		if m.Role != "tool" {
			continue
		}
		if len(m.Content) <= cutoff {
			continue
		}
		head := m.Content[:keep]
		tail := m.Content[len(m.Content)-2*keep:]
		truncated := len(m.Content) - 3*keep
		out[i].Content = head +
			"\n\n[... truncated " + strconv.Itoa(truncated) + " chars ...]\n\n" +
			tail
		changed = true
	}
	if !changed {
		// Avoid a misleading "different slice but same
		// content" return — caller will compare and
		// correctly conclude "no change".
		return messages
	}
	return out
}

// MaybeCompact looks at the message list and, if it is
// over the configured threshold, calls summarizer.Summarize
// to compress the older messages into a single system
// message. Returns (newMsgs, true, nil) on success and
// (original, false, nil) when compaction is not needed or
// not possible. The original is never mutated.
//
// Compaction contract:
//
//  1. We do not touch the trailing KeepRecentMessages
//     messages — they are the model's "current" exchange
//     and must survive intact.
//  2. We do not compact unless there are at least 4
//     older messages to summarize (smaller sets are not
//     worth an LLM call).
//  3. If summarizer.Summarize returns an error, we return
//     the original slice unchanged and report
//     (msgs, false, err) so the caller can log the cause.
//  4. If the resulting summary is bigger than the original
//     slice (which can happen on very short histories
//     where the LLM adds a lot of preamble), we discard
//     the compaction and return the original. The caller
//     can detect this by re-running EstimateTokens.
//
// The synthetic summary message has role=system and a
// short header so the model knows the content is a
// recap, not a fresh instruction.
func (m *Manager) MaybeCompact(
	ctx context.Context,
	messages []llm.Message,
	summarizer Summarizer,
) ([]llm.Message, bool, error) {
	if m == nil || summarizer == nil || len(messages) == 0 {
		return messages, false, nil
	}
	tokens := EstimateTokens(messages)
	threshold := int(float64(m.policy.MaxTokens) * m.policy.CompactThreshold)
	if tokens < threshold {
		return messages, false, nil
	}
	// 2. Choose the slice to compact.
	keep := m.policy.KeepRecentMessages
	if keep < 0 {
		keep = 0
	}
	boundary := len(messages) - keep
	if boundary <= 0 {
		// Everything is "recent" — nothing to compact.
		return messages, false, nil
	}
	if boundary < 4 {
		// Not enough older messages to justify an LLM
		// call. (1-3 messages is rarely 75% of a 30K
		// window, but a Config with a small MaxTokens
		// could get here; refuse rather than spend
		// a round-trip on a marginal win.)
		return messages, false, nil
	}
	older := messages[:boundary]
	summary, err := summarizer.Summarize(ctx, older)
	if err != nil {
		return messages, false, fmt.Errorf("compact: summarizer: %w", err)
	}
	// 3. Build the new slice and verify the summary
	//    actually shrunk the payload. If not, abandon.
	summaryMsg := llm.Message{
		Role: "system",
		Content: "## Earlier context (summarized)\n" +
			summary +
			"\n\n[Note: this is a recap of earlier turns. " +
			"Do not invent details; use memory.recall if you " +
			"need to verify a specific fact.]",
	}
	newMsgs := make([]llm.Message, 0, 1+keep)
	newMsgs = append(newMsgs, summaryMsg)
	newMsgs = append(newMsgs, messages[boundary:]...)
	newTokens := EstimateTokens(newMsgs)
	if newTokens >= tokens {
		// Compaction did not help; keep the original so
		// the model still has full context (it will hit
		// the window on the next turn and we can try
		// again with a tighter policy).
		return messages, false, nil
	}
	return newMsgs, true, nil
}

// PrepareForCall is the single entry point the loop calls
// before every LLM invocation. It applies the cheap
// PruneToolResults step first (no LLM cost) and only then
// runs the more expensive MaybeCompact. If either step
// fails, the original messages are returned — the loop
// should still complete its turn, just with a slightly
// larger context than ideal.
//
// The `compacted` return value is true if either step
// actually changed the slice. The loop can use it for
// logging ("compacted: 12.4K → 3.1K tokens, 7 → 1 summary").
func (m *Manager) PrepareForCall(
	ctx context.Context,
	messages []llm.Message,
	summarizer Summarizer,
) ([]llm.Message, bool, error) {
	if m == nil {
		return messages, false, nil
	}
	out := PruneToolResults(messages, m.policy.ToolResultKeepChars)
	prunedChanged := !sameContent(out, messages)

	out, compacted, err := m.MaybeCompact(ctx, out, summarizer)
	if err != nil {
		// Surface the error but keep the (pruned)
		// output so the loop can continue. The loop
		// logs the cause and proceeds.
		return out, prunedChanged, err
	}
	return out, prunedChanged || compacted, nil
}

// sameContent is a shallow-content equality check used by
// PrepareForCall to decide whether the prune step actually
// changed anything. We do not compare ToolCalls or other
// fields because PruneToolResults only touches Content.
func sameContent(a, b []llm.Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Content != b[i].Content {
			return false
		}
	}
	return true
}

// FormatPolicy renders the policy as a short key=value
// block, suitable for INFO log lines like
// "context policy: max=30000 threshold=0.75 keep=6 prune=500".
func (m *Manager) FormatPolicy() string {
	if m == nil {
		return "(no context manager)"
	}
	p := m.policy
	var b strings.Builder
	fmt.Fprintf(&b, "max=%d threshold=%.2f keep_recent=%d prune_chars=%d",
		p.MaxTokens, p.CompactThreshold, p.KeepRecentMessages, p.ToolResultKeepChars)
	return b.String()
}
