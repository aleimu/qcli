// Non-interactive -chat mode. Pulled out of cmd/qcli/main.go during
// PR2 of doc/PLAN.md so the chat-mode wiring (hook assembly, stream
// forcing, single-turn orchestration) lives next to its tests rather
// than buried in a 268-line main.
//
// RunChatMode is the only public entry point here. It blocks until the
// agent loop finishes its single turn, then returns the process exit
// code. The caller (Run in root.go) is expected to forward the code
// to os.Exit.
package cli

import (
	"bufio"
	"context"
	"fmt"
	"os"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/logging"
)

// RunChatMode executes a single agent turn non-interactively, writing
// the LLM's text and tool events to stdout. If streamOverride is true,
// Plan C streaming is forced on (regardless of config). Returns the
// process exit code (0 on success, 1 if the agent loop errored).
func RunChatMode(ctx context.Context, loop *agent.Loop, logger *logging.Logger, msg string, streamOverride bool) int {
	if streamOverride {
		loop.SetStreaming(true)
		logger.InfoStdout("MAIN", "streaming mode: forced on by -streaming flag")
	}

	// Use a small bufio.Writer around stdout and flush after every
	// chunk so the user sees text appear in real time even when stdout
	// is a pipe or a file (both of which are block-buffered at the OS
	// level by default).
	out := bufio.NewWriterSize(os.Stdout, 4096)
	defer out.Flush()

	hooks := agent.Hooks{
		OnTextChunk: func(text string) {
			out.WriteString(text)
			if err := out.Flush(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: stdout flush failed: %v\n", err)
			}
		},
		OnToolCall: func(name, args, result string) {
			fmt.Fprintf(out, "\n[tool: %s]\n", name)
			if len(args) > 200 {
				args = args[:200] + "..."
			}
			fmt.Fprintf(out, "[args: %s]\n", args)
			if len(result) > 200 {
				result = result[:200] + "..."
			}
			fmt.Fprintf(out, "[result: %s]\n", result)
			if err := out.Flush(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: stdout flush failed: %v\n", err)
			}
		},
	}

	if logger != nil {
		logger.Debug("MAIN", fmt.Sprintf("-chat: %q (streaming=%v)", truncateForLog(msg, 120), streamOverride || loop.IsStreaming()))
	}

	resp, err := loop.RunOnce(ctx, msg, hooks)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	// Trailing newline so the shell prompt doesn't glue to the last
	// word of the response.
	out.WriteString("\n")
	out.Flush()
	_ = resp // hooks already wrote the content; resp kept for log/debug.
	return 0
}

// truncateForLog shortens long user input for debug lines, to keep
// the log readable when the -chat message is a multi-line prompt.
func truncateForLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
