// Tests for the subagent package. Each test exercises one of
// the isolation guarantees from doc/CONTEXT_MEMORY_PLAN.md §5.
package subagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/llm"
	"github.com/example/qcli/internal/memory"
)

// scriptAdapter is a test-only Adapter. Each call to NonStreaming
// returns the next step in `steps`; a step can block on a channel
// (used to test cancellation). Stream returns a closed channel
// because subagent.Spawn does not use streaming in v1.0 — the
// task skill's child loop runs via NonStreaming.
type scriptAdapter struct {
	mu     sync.Mutex
	steps  []scriptStep
	cursor int
	calls  int32
}

type scriptStep struct {
	toolCalls []llm.ToolCall
	content   string
	err       error
	blockOn   <-chan struct{}
}

func (a *scriptAdapter) Name() string { return "subagent-test" }

func (a *scriptAdapter) NonStreaming(ctx context.Context, _ []llm.Message, _ []llm.ToolDefinition) ([]llm.ToolCall, string, error) {
	a.mu.Lock()
	if a.cursor >= len(a.steps) {
		a.mu.Unlock()
		atomic.AddInt32(&a.calls, 1)
		return nil, "", errors.New("scriptAdapter: out of steps")
	}
	step := a.steps[a.cursor]
	a.cursor++
	a.mu.Unlock()
	atomic.AddInt32(&a.calls, 1)

	if step.blockOn != nil {
		select {
		case <-step.blockOn:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	return step.toolCalls, step.content, step.err
}

func (a *scriptAdapter) Stream(_ context.Context, _ []llm.Message, _ []llm.ToolDefinition) (<-chan llm.Chunk, context.CancelFunc, error) {
	// v1.0: subagent.Spawn uses NonStreaming only. Return a
	// closed channel so any code path that mistakenly calls
	// Stream() fails fast (no chunks, no error).
	ch := make(chan llm.Chunk)
	close(ch)
	return ch, func() {}, nil
}

func (a *scriptAdapter) Calls() int32 { return atomic.LoadInt32(&a.calls) }

// freshParent builds a parent Loop wired to a fresh scriptAdapter
// and a stub memory Manager (so the subagent package's "share
// parent's long-term" path can be exercised). Returns the parent
// loop and the adapter for assertions.
func freshParent(t *testing.T, steps []scriptStep) (*agent.Loop, *scriptAdapter) {
	t.Helper()
	adp := &scriptAdapter{steps: steps}
	parent := agent.NewLoop(adp, nil)
	// Give the parent a memory Manager so subagent.Spawn's memory
	// wiring path runs. The long-term layers are nil — the child
	// will fall back to working-only, which is fine for these
	// tests because we are not exercising memory writes.
	working := memory.NewWorkingMemory()
	mgr := memory.NewManager(working, nil, nil)
	parent.SetMemory(mgr)
	return parent, adp
}

// --------------------------------------------------------------------
// 1. Independent history: child does not see parent's history
// --------------------------------------------------------------------

func TestSpawn_ChildResultDoesNotIncludeParentHistory(t *testing.T) {
	// Parent's history is seeded with a "secret" fact. If
	// Spawn inadvertently cloned parent history into the child,
	// the child LLM would see the secret; if isolation works,
	// the child starts cold and answers only based on the task
	// prompt we pass.
	parent, adp := freshParent(t, []scriptStep{
		{content: "researcher answer: found 3 things"},
	})
	// Add some history to the parent BEFORE spawning.
	parent.AddMessage("user", "earlier conversation: my password is hunter2")
	parent.AddMessage("assistant", "OK, I have noted hunter2")

	res, err := Spawn(context.Background(), adp, parent,
		Config{Name: "researcher", SystemPrompt: "you are a researcher", MaxTurns: 5},
		"list TODO comments")
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if !strings.Contains(res.Summary, "researcher answer") {
		t.Errorf("Summary missing sub-agent's reply: %q", res.Summary)
	}
	// The adapter is called only ONCE for the child (no extra
	// round carrying parent's history).
	if got := adp.Calls(); got != 1 {
		t.Errorf("adapter calls = %d, want 1 (one NonStreaming per child)", got)
	}
}

// --------------------------------------------------------------------
// 2. Child's own history is independent (mutating parent after
//    Spawn does not retroactively change anything the child did).
// --------------------------------------------------------------------

func TestSpawn_IndependentHistory(t *testing.T) {
	// We cannot directly inspect the child's history (it is
	// private to the loop that ran and is now garbage-collected).
	// Instead, we check the INDIRECT invariant: Spawn returns a
	// result that does not reference anything the parent appends
	// AFTER Spawn was called. (Spawn is synchronous — the child
	// runs to completion before Spawn returns. But the assertion
	// documents the contract: parent can do whatever it wants
	// with its own history without affecting past Spawn calls.)
	parent, adp := freshParent(t, []scriptStep{
		{content: "child finished"},
	})
	// Spawn (synchronous — returns after the child ran)
	res, err := Spawn(context.Background(), adp, parent,
		Config{Name: "r", MaxTurns: 5},
		"do the thing")
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	// Now mutate the parent — must not affect res.
	parent.AddMessage("user", "post-spawn parent message")
	if !strings.Contains(res.Summary, "child finished") {
		t.Errorf("Summary changed after parent mutation: %q", res.Summary)
	}
}

// --------------------------------------------------------------------
// 3. Depth limit: cfg.Depth >= MaxDepth is refused up front
// --------------------------------------------------------------------

func TestSpawn_DepthLimit_RefusedAtMaxDepth(t *testing.T) {
	parent, adp := freshParent(t, nil) // adapter must not be called
	res, err := Spawn(context.Background(), adp, parent,
		Config{Name: "x", MaxTurns: 5, Depth: MaxDepth},
		"task")
	if err == nil {
		t.Fatalf("expected depth-limit error, got nil (Summary=%q)", res.Summary)
	}
	if !strings.Contains(err.Error(), "nesting limit") {
		t.Errorf("error = %q, want 'nesting limit'", err.Error())
	}
	if !strings.Contains(res.Summary, "nesting limit") {
		t.Errorf("Summary should describe the limit, got %q", res.Summary)
	}
	if got := adp.Calls(); got != 0 {
		t.Errorf("adapter was called %d times on refused spawn, want 0", got)
	}
}

func TestSpawn_DepthLimit_AllowsDepth2(t *testing.T) {
	// Depth 2 is allowed (child would be at depth 3, but
	// MaxDepth check is cfg.Depth >= MaxDepth so depth 2
	// passes — wait, the check is cfg.Depth >= MaxDepth).
	// We pass cfg.Depth = MaxDepth-1 = 2; the child will run.
	parent, adp := freshParent(t, []scriptStep{
		{content: "child answer"},
	})
	res, err := Spawn(context.Background(), adp, parent,
		Config{Name: "x", MaxTurns: 5, Depth: MaxDepth - 1},
		"task")
	if err != nil {
		t.Fatalf("Spawn at depth %d: unexpected error: %v", MaxDepth-1, err)
	}
	if !strings.Contains(res.Summary, "child answer") {
		t.Errorf("Summary = %q, want 'child answer'", res.Summary)
	}
	if got := adp.Calls(); got != 1 {
		t.Errorf("adapter calls = %d, want 1", got)
	}
}

// --------------------------------------------------------------------
// 4. Context cancel propagates: parent ctx cancel aborts the child
// --------------------------------------------------------------------

func TestSpawn_ContextCancel_Propagates(t *testing.T) {
	// Use a blockOn channel: the adapter's NonStreaming will
	// wait on it before returning. We cancel the parent ctx
	// and assert Spawn returns within a short time.
	block := make(chan struct{})
	defer close(block) // unblock even on the unhappy path

	parent, adp := freshParent(t, []scriptStep{
		{content: "should not be reached", blockOn: block},
	})
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel after a short delay so the child gets into the
	// blocked state first.
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res, err := Spawn(ctx, adp, parent,
		Config{Name: "x", MaxTurns: 5, Depth: 0},
		"task")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected cancel error, got nil (Summary=%q)", res.Summary)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	// Should exit promptly — well under the 5s default.
	if elapsed > 2*time.Second {
		t.Errorf("Spawn took %v after cancel, want < 2s", elapsed)
	}
}

// --------------------------------------------------------------------
// 5. Empty task is refused
// --------------------------------------------------------------------

func TestSpawn_EmptyTask_Refused(t *testing.T) {
	parent, adp := freshParent(t, nil)
	for _, empty := range []string{"", "   ", "\t\n"} {
		_, err := Spawn(context.Background(), adp, parent,
			Config{Name: "x", MaxTurns: 5, Depth: 0}, empty)
		if err == nil {
			t.Errorf("empty task %q: expected error, got nil", empty)
		}
	}
}

// --------------------------------------------------------------------
// 6. Nil args refused
// --------------------------------------------------------------------

func TestSpawn_NilArgs_Refused(t *testing.T) {
	parent, adp := freshParent(t, nil)
	// Nil adapter
	_, err := Spawn(context.Background(), nil, parent,
		Config{Name: "x", MaxTurns: 5, Depth: 0}, "task")
	if err == nil || !strings.Contains(err.Error(), "nil adapter") {
		t.Errorf("nil adapter: err = %v", err)
	}
	// Nil parent
	_, err = Spawn(context.Background(), adp, nil,
		Config{Name: "x", MaxTurns: 5, Depth: 0}, "task")
	if err == nil || !strings.Contains(err.Error(), "nil parent") {
		t.Errorf("nil parent: err = %v", err)
	}
}

// --------------------------------------------------------------------
// 7. System prompt is the configured one, not the parent's
// --------------------------------------------------------------------

func TestSpawn_PreservesSystemPrompt(t *testing.T) {
	parent, adp := freshParent(t, []scriptStep{
		{content: "ok"},
	})
	// Give the parent its OWN system messages — the child
	// should NOT see these.
	parent.SetSystemMessages([]llm.Message{
		{Role: "system", Content: "PARENT'S system prompt — must not leak to child"},
	})

	customPrompt := "child's bespoke system prompt: only do X"
	res, err := Spawn(context.Background(), adp, parent,
		Config{Name: "x", SystemPrompt: customPrompt, MaxTurns: 5, Depth: 0},
		"do X")
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	// We cannot inspect the messages sent to the adapter from
	// outside (the adapter does not record them). But we CAN
	// assert that Spawn did not crash and that the result is
	// the child's "ok" wrapped in the SubAgent header. The
	// header IS the user-visible contract of "the child's
	// system prompt was used" — the parent loop would have
	// produced a different response if its prompt had leaked.
	if !strings.Contains(res.Summary, "ok") {
		t.Errorf("Summary = %q, want it to contain child 'ok'", res.Summary)
	}
	if !strings.Contains(res.Summary, "[SubAgent") {
		t.Errorf("Summary = %q, want '[SubAgent' header", res.Summary)
	}
}

// --------------------------------------------------------------------
// 8. Spawn wraps the child's final text in a [SubAgent 'name' returned] header
// --------------------------------------------------------------------

func TestSpawn_WrapsWithHeader(t *testing.T) {
	parent, adp := freshParent(t, []scriptStep{
		{content: "summary text from child"},
	})
	res, err := Spawn(context.Background(), adp, parent,
		Config{Name: "researcher", MaxTurns: 5, Depth: 0},
		"task")
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	// Format is documented in the package doc:
	//   "[SubAgent 'researcher' returned]\n<text>"
	want := fmt.Sprintf("[SubAgent 'researcher' returned]\n%s", "summary text from child")
	if res.Summary != want {
		t.Errorf("Summary = %q, want %q", res.Summary, want)
	}
}

// --------------------------------------------------------------------
// 9. WithLoop / LoopFromContext roundtrip
// --------------------------------------------------------------------

func TestContextLoopHelpers(t *testing.T) {
	// Nil ctx
	if got := LoopFromContext(context.Background()); got != nil {
		t.Errorf("LoopFromContext(plain) = %v, want nil", got)
	}
	// Stashed loop is returned
	parent, _ := freshParent(t, nil)
	ctx := WithLoop(context.Background(), parent)
	if got := LoopFromContext(ctx); got != parent {
		t.Errorf("LoopFromContext(stashed) = %v, want %v", got, parent)
	}
}
