// Package qcontext implements the agent's context-window
// discipline: token estimation, automatic compaction when the
// history gets close to the model's window, and head/tail
// pruning of large tool results.
//
// The package name is `qcontext` (not `context`) so callers
// can import both this package and the standard library
// `context` package without an alias.
//
// Three policies, one entry point:
//
//   1. PruneToolResults always runs (cheap, no LLM call).
//   2. MaybeCompact runs only when estimated tokens exceed
//      MaxTokens * CompactThreshold. It calls the
//      Summarizer (an LLM-backed function) to compress the
//      older history into a single system message.
//   3. The combined PrepareForCall entry point runs both,
//      in order, and returns the prepared message list.
//
// Failures are non-fatal: if the summarizer errors, or the
// summary is bigger than what we tried to compress,
// PrepareForCall returns the (un-compacted) messages
// unchanged. The loop's buildMessages then continues with
// the original history rather than crashing.
package qcontext

import (
	"github.com/example/qcli/internal/llm"
)

// DefaultPolicy is the policy used when Config.Context is the
// zero value. Sized for a 30K-token window with a 25% safety
// margin: we start pruning/compacting when the estimated
// payload crosses 22.5K tokens.
//
// These values are also the ones written into config.example.yaml
// so the user has a concrete starting point.
var DefaultPolicy = Policy{
	MaxTokens:           30000,
	CompactThreshold:    0.75,
	KeepRecentMessages:  6,
	ToolResultKeepChars: 500,
}

// Policy is the user's tuning surface for the context manager.
// All fields are optional — see DefaultPolicy for the values
// applied when the config block is missing.
type Policy struct {
	// MaxTokens is the model's effective context window in
	// tokens. The estimator + compaction logic compare the
	// estimated history size against MaxTokens *
	// CompactThreshold to decide whether to compact.
	//
	// Default 30000. Pick a value slightly below the model's
	// raw window to leave headroom for the response.
	MaxTokens int

	// CompactThreshold is the fraction of MaxTokens at which
	// auto-compaction kicks in. 0.75 = "compact when we have
	// used 75% of the window". Lower values compact earlier
	// (more aggressive, fewer near-window blowups, but more
	// LLM calls spent summarizing). Default 0.75.
	//
	// 0 means "never auto-compact" (only manual /compact).
	// 1.0 means "compact only when we are already over".
	CompactThreshold float64

	// KeepRecentMessages is the number of most-recent
	// messages that are NEVER compacted. Compaction only
	// touches messages[:len-KeepRecentMessages]; the
	// trailing slice is preserved verbatim. Default 6 (one
	// user/assistant tool-result triplet of the current
	// exchange).
	KeepRecentMessages int

	// ToolResultKeepChars is the per-message size cap for
	// tool result content. Tool results larger than 2*keep
	// characters have their head and tail preserved and the
	// middle replaced with a "[... truncated ...]" marker.
	// The split is 1/3 head + 2/3 tail because the
	// "interesting" output (errors, last status, totals)
	// is almost always at the end.
	//
	// Default 500. Set to 0 to disable tool-result pruning
	// entirely (e.g. for short-running tests).
	ToolResultKeepChars int
}

// EstimateTokens returns a rough token count for the given
// message list. The estimator is intentionally coarse —
// 4 chars per token for mostly-Latin text, 1.5 chars per
// token for CJK-heavy text. The 30% safety margin baked
// into the default policy (75% threshold on a 30K window)
// absorbs the ±20% accuracy of this approximation.
//
// Why not call a real tokenizer?
//
//   - tiktoken is a CGO dependency or a wasm blob; both
//     complicate cross-compilation and binary size.
//   - We only need an ESTIMATE for "is the window full
//     yet?"; the precise count does not change the answer.
//   - A future v1.1 may wire tiktoken in for the final 5%
//     precision near the window edge; the public API
//     (EstimateTokens) stays the same.
//
// The estimator counts RUNE length (not bytes) of Content
// + ToolCall.Arguments + ToolCall.Function.Name, all
// summed per message. Counting bytes would over-estimate
// CJK content by 3x (each CJK rune is 3 UTF-8 bytes).
// System messages are counted like any other (we cannot
// skip them without losing the model's "what am I?"
// instructions).
func EstimateTokens(messages []llm.Message) int {
	total := 0
	for _, m := range messages {
		n := runeLen(m.Content)
		for _, tc := range m.ToolCalls {
			n += runeLen(tc.Function.Name) + runeLen(tc.Function.Arguments)
		}
		if n == 0 {
			continue
		}
		// Per-message content mix: if more than 30% of the
		// non-whitespace runes are CJK, treat the message
		// as CJK-heavy and use the denser character/token
		// ratio. Otherwise assume Latin.
		if isMostlyCJK(m.Content) {
			total += n * 2 / 3
		} else {
			total += n / 4
		}
	}
	return total
}

// runeLen returns the number of Unicode code points in s.
// Equivalent to len([]rune(s)) but avoids the allocation
// of the intermediate slice. Used by the estimator to
// give CJK text a fair character count.
func runeLen(s string) int {
	n := 0
	for range s {
		n++
	}
	return n
}

// isMostlyCJK returns true if at least 30% of the non-whitespace
// runes in s fall within the CJK Unicode ranges (CJK Unified
// Ideographs + Hiragana + Katakana + Hangul). The 30% cutoff
// is a heuristic — "mostly English with one Chinese sentence"
// stays on the Latin branch because the CJK content is a
// minority of the message and the Latin ratio is conservative
// enough to over-estimate rather than under.
func isMostlyCJK(s string) bool {
	if s == "" {
		return false
	}
	var cjk, total int
	for _, r := range s {
		// Skip whitespace — a message padded with spaces
		// should not change the CJK fraction.
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		total++
		if isCJKRune(r) {
			cjk++
		}
	}
	if total == 0 {
		return false
	}
	return cjk*10 >= total*3 // 30% threshold
}

// isCJKRune reports whether r is in one of the common CJK
// Unicode blocks. Defined here (vs. in a shared runes pkg)
// because the only call site is isMostlyCJK above.
func isCJKRune(r rune) bool {
	switch {
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0x3040 && r <= 0x309F: // Hiragana
		return true
	case r >= 0x30A0 && r <= 0x30FF: // Katakana
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul Syllables
		return true
	}
	return false
}
