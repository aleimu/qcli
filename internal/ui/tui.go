package ui

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/logging"
)

// escGracePeriod is the maximum time we wait for the in-flight agent
// goroutine to honor cancellation after ESC. After this, we log a
// warning and return to the prompt anyway — the goroutine will finish
// in the background and its output will be discarded.
const escGracePeriod = 2 * time.Second

// TUI handles console interaction with streaming output and ESC interrupt.
type TUI struct {
	logger *logging.Logger
	agent  *agent.Loop
	mu     sync.Mutex
	stdin  *bufio.Reader
}

// New creates a TUI instance.
func New(logger *logging.Logger, agent *agent.Loop) *TUI {
	return &TUI{
		logger: logger,
		agent:  agent,
		stdin:  bufio.NewReader(os.Stdin),
	}
}

// Prompt prints the prompt and reads a single line of input.
// Returns empty string + io.EOF when stdin is closed.
func (t *TUI) Prompt() (string, error) {
	fmt.Print("> ")
	line, err := t.stdin.ReadString('\n')
	if err != nil {
		// Any error (including EOF) means we should stop
		return "", fmt.Errorf("EOF")
	}
	return strings.TrimSpace(line), nil
}

// Run starts the interactive loop.
func (t *TUI) Run(ctx context.Context) {
	fmt.Println("qcli MVP - AI CLI (type 'exit' to quit)")
	fmt.Println("-------------------------------------")

	// ESC monitoring goroutine — only active on Windows
	escCh := make(chan struct{}, 1)
	go func() {
		if isWindows() {
			MonitorESC(escCh)
		}
	}()

	for {
		line, err := t.Prompt()
		if err != nil {
			// EOF or read error — exit gracefully
			if strings.Contains(err.Error(), "EOF") {
				fmt.Println("\nGoodbye!")
			} else {
				fmt.Fprintf(os.Stderr, "\nInput error: %v\n", err)
			}
			break
		}
		if line == "" {
			// Empty line — skip, re-prompt
			continue
		}
		if strings.ToLower(line) == "exit" {
			fmt.Println("Goodbye!")
			break
		}

		t.logger.Info("USER", line)

		// Drain any stale ESC signal from previous turn
		drainESC(escCh)

		type result struct {
			resp string
			err  error
		}
		resCh := make(chan result, 1)

		// Each turn gets its own cancellable context. The TUI's
		// outer ctx propagates "session should end" semantics
		// (e.g. SIGINT); the turn context adds per-turn
		// cancellation triggered by ESC.
		turnCtx, cancelTurn := context.WithCancel(ctx)

		go func() {
			// Close over cancelTurn so the goroutine can self-clean
			// if the result is delivered to a different consumer.
			defer cancelTurn()
			resp, _, err := t.agent.Run(turnCtx, line)
			resCh <- result{resp: resp, err: err}
		}()

		select {
		case r := <-resCh:
			cancelTurn() // safety net
			if r.err != nil && r.err != context.Canceled {
				fmt.Fprintf(os.Stderr, "Error: %v\n", r.err)
			}
			// The response has already been streamed to stdout via logger.StreamWrite.
			// Just add a trailing newline for separation from the next prompt.
			fmt.Println()
		case <-escCh:
			fmt.Println("\n[interrupted by ESC]")
			cancelTurn() // tell agent.Run to stop

			// Wait up to escGracePeriod for the goroutine to actually exit.
			// If it doesn't, log a warning and continue.
			select {
			case <-resCh:
				// clean exit
			case <-time.After(escGracePeriod):
				fmt.Fprintf(os.Stderr, "\n[warning: agent did not stop within %s, continuing]\n", escGracePeriod)
			}
		}
	}
}

// drainESC removes any pending ESC signal from the channel.
func drainESC(ch <-chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// IsWindows returns true if running on Windows.
func IsWindows() bool {
	return strings.Contains(strings.ToLower(os.Getenv("OS")), "windows") ||
		strings.Contains(strings.ToLower(os.Getenv("COMSPEC")), "cmd.exe")
}
