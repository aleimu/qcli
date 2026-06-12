package qcontext

import (
	"context"
	"fmt"
	"strings"

	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/logging"
)

// LLMSummarizer is the default Summarizer implementation. It
// renders the older messages into a single prompt and asks
// the LLM to produce a ≤200-character Chinese-or-English
// summary preserving decisions, constraints, and important
// facts.
//
// Why "decisions / constraints / facts" as the summary
// structure?
//
//   - Decisions: "we will use tabs for Go files" — the
//     rationale and the rule itself.
//   - Constraints: "do not modify the .ssh directory" — the
//     user-imposed limit that future turns must respect.
//   - Facts: "the project uses MiniMax, not OpenAI" — the
//     state of the world that the next turn needs.
//
// Those three buckets are what a 200-character summary can
// reasonably carry; the model's longer-term memory (and the
// memory skill) covers the rest.
//
// The summarizer does NOT log the actual model response
// (it may include user PII or a long blob). It logs a
// fixed-format "[Summarizer] in=N out=M" line so an
// operator can audit usage without reading the content.
type LLMSummarizer struct {
	adapter llm.Adapter
	logger  *logging.Logger
}

// NewLLMSummarizer returns a summarizer that calls the
// given adapter. The adapter must support NonStreaming
// (every built-in adapter does). The logger is optional;
// pass nil to silence the audit log.
func NewLLMSummarizer(adapter llm.Adapter, logger *logging.Logger) *LLMSummarizer {
	return &LLMSummarizer{adapter: adapter, logger: logger}
}

// Summarize renders messages to a prompt and asks the LLM
// for a summary. Returns the raw response string; the
// caller wraps it in a system message via Manager.MaybeCompact.
func (s *LLMSummarizer) Summarize(ctx context.Context, messages []llm.Message) (string, error) {
	if s == nil || s.adapter == nil {
		return "", fmt.Errorf("summarizer: nil adapter")
	}
	if len(messages) == 0 {
		return "", nil
	}

	// Render the older slice as a numbered transcript. We
	// deliberately do NOT include role=tool messages'
	// full content — they are usually long and rarely
	// interesting at the summary level. They are still
	// referenced by index so the model knows there WAS a
	// tool call.
	var prompt strings.Builder
	prompt.WriteString("用 ≤ 200 字 (中文或英文) 总结以下 agent 对话.\n")
	prompt.WriteString("保留: (1) 关键决定 (2) 约束/限制 (3) 重要事实.\n")
	prompt.WriteString("省略: 已尝试但失败的尝试 (除非教训很关键).\n\n")
	for i, m := range messages {
		role := m.Role
		if role == "" {
			role = "?"
		}
		fmt.Fprintf(&prompt, "[%d] %s: %s\n", i, role, truncateForSummary(m.Content))
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&prompt, "    tool_call: %s(%s)\n", tc.Function.Name, truncateForSummary(tc.Function.Arguments))
		}
	}

	req := []llm.Message{
		{Role: "system", Content: "You are a concise summarizer. Output the summary directly, no preamble, no 'Here is the summary:'."},
		{Role: "user", Content: prompt.String()},
	}
	_, content, err := s.adapter.NonStreaming(ctx, req, nil)
	if err != nil {
		return "", fmt.Errorf("summarizer: LLM call: %w", err)
	}
	if s.logger != nil {
		s.logger.InfoStdout("SUMMARIZER", fmt.Sprintf("compacted %d messages -> %d chars", len(messages), len(content)))
	}
	return strings.TrimSpace(content), nil
}

// truncateForSummary caps a single message's body in the
// transcript. We do not want to push a 50K-char tool result
// into the summarizer's input — the summary would have
// nothing useful to say about it. 400 chars per message
// is enough to convey the gist.
func truncateForSummary(s string) string {
	const cap = 400
	if len(s) <= cap {
		return s
	}
	return s[:cap] + "...[truncated]"
}
