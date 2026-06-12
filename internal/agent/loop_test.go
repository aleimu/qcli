package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example/qcli/internal/llm"
)

// scriptAdapter is a programmable Adapter used only by tests. Each
// call to NonStreaming returns the next step in the script. A step
// can block on a channel to simulate a slow LLM — which is what we
// need to test cancellation.
//
// Each call to Stream returns the next entry in streamSteps (a slice
// of pre-built llm.Chunk sequences). If streamSteps is empty, Stream
// returns an already-closed channel — i.e. the test did not configure
// any streaming responses and any Stream() call by the loop under test
// will return immediately with no chunks.
type scriptAdapter struct {
	mu sync.Mutex

	// NonStreaming script
	steps  []scriptStep
	cursor int
	calls  int

	// Streaming script. Each entry is the sequence of chunks one
	// Stream() call should emit. Popped in order on each Stream() call.
	streamSteps [][]llm.Chunk
	sCursor     int
	sCalls      int
}

// Calls returns how many times NonStreaming was invoked.
func (a *scriptAdapter) Calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// StreamCalls returns how many times Stream was invoked.
func (a *scriptAdapter) StreamCalls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sCalls
}

type scriptStep struct {
	toolCalls []llm.ToolCall
	content   string
	err       error
	// blockOn, if non-nil, is awaited before returning. Used to
	// simulate a long-running LLM call. Honors ctx.
	blockOn <-chan struct{}
}

func (a *scriptAdapter) Name() string { return "script" }

func (a *scriptAdapter) NonStreaming(ctx context.Context, _ []llm.Message, _ []llm.ToolDefinition) ([]llm.ToolCall, string, error) {
	a.mu.Lock()
	if a.cursor >= len(a.steps) {
		a.mu.Unlock()
		return nil, "", errors.New("scriptAdapter: out of steps")
	}
	step := a.steps[a.cursor]
	a.cursor++
	a.calls++
	a.mu.Unlock()

	if step.blockOn != nil {
		select {
		case <-step.blockOn:
			// proceed
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	return step.toolCalls, step.content, step.err
}

func (a *scriptAdapter) Stream(ctx context.Context, _ []llm.Message, _ []llm.ToolDefinition) (<-chan llm.Chunk, context.CancelFunc, error) {
	a.mu.Lock()
	if len(a.streamSteps) == 0 || a.sCursor >= len(a.streamSteps) {
		a.mu.Unlock()
		ch := make(chan llm.Chunk)
		close(ch)
		return ch, func() {}, nil
	}
	chunks := a.streamSteps[a.sCursor]
	a.sCursor++
	a.sCalls++
	a.mu.Unlock()

	ch := make(chan llm.Chunk, len(chunks)+1)
	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(ch)
		for _, c := range chunks {
			select {
			case ch <- c:
			case <-cancelCtx.Done():
				return
			}
		}
	}()
	return ch, cancel, nil
}

// echoSkill is a fake skill that prepends "echo:" to its input and
// records each call.
type echoSkill struct {
	mu    sync.Mutex
	calls []string
}

func (s *echoSkill) Name() string        { return "echo" }
func (s *echoSkill) Description() string { return "Echoes the input back. For tests." }
func (s *echoSkill) Execute(_ context.Context, input string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, input)
	return "echo:" + input, nil
}
func (s *echoSkill) ToolSchema() llm.ToolDefinition {
	return llm.ToolDefinition{
		Type: "function",
		Function: struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Parameters  any    `json:"parameters"`
		}{
			Name:        "echo",
			Description: "Echoes input back",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"msg": map[string]any{"type": "string"}},
				"required":   []string{"msg"},
			},
		},
	}
}

func makeEchoCall(id, arg string) llm.ToolCall {
	var tc llm.ToolCall
	tc.ID = id
	tc.Type = "function"
	tc.Function.Name = "echo"
	tc.Function.Arguments = fmt.Sprintf(`{"msg":%q}`, arg)
	return tc
}

// freshLoop constructs a Loop with the given adapter, the echo skill
// registered, and a no-op logger.
func freshLoop(t *testing.T, a *scriptAdapter) (*Loop, *echoSkill) {
	t.Helper()
	// Save and restore global registry around the test.
	prev := snapshotRegistry()
	t.Cleanup(func() { restoreRegistry(prev) })

	echo := &echoSkill{}
	registerForTest(echo)
	return NewLoop(a, nil), echo
}

func TestLoop_Run_MultiTurn_HappyPath(t *testing.T) {
	adapter := &scriptAdapter{
		steps: []scriptStep{
			// turn 1: assistant asks to call echo("hello")
			{toolCalls: []llm.ToolCall{makeEchoCall("c1", "hello")}, content: ""},
			// turn 2: assistant asks to call echo("world")
			{toolCalls: []llm.ToolCall{makeEchoCall("c2", "world")}, content: ""},
			// turn 3: assistant returns final text
			{content: "all done"},
		},
	}
	loop, echo := freshLoop(t, adapter)

	resp, _, err := loop.Run(context.Background(), "do two things")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "all done" {
		t.Errorf("resp=%q want %q", resp, "all done")
	}
	if got := len(echo.calls); got != 2 {
		t.Errorf("echo called %d times, want 2", got)
	}
	if echo.calls[0] != `{"msg":"hello"}` {
		t.Errorf("first call args=%q", echo.calls[0])
	}
	if echo.calls[1] != `{"msg":"world"}` {
		t.Errorf("second call args=%q", echo.calls[1])
	}
}

func TestLoop_Run_CanceledMidFlight(t *testing.T) {
	// The first script step blocks until released OR ctx cancelled.
	release := make(chan struct{})
	adapter := &scriptAdapter{
		steps: []scriptStep{
			{toolCalls: []llm.ToolCall{makeEchoCall("c1", "never")}, content: "", blockOn: release},
		},
	}
	loop, _ := freshLoop(t, adapter)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, _, err := loop.Run(ctx, "trigger cancel")
		done <- err
	}()

	// Let the goroutine enter the blocked call.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		// Expect context.Canceled; not nil, not any other error.
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err=%v, want context.Canceled", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Run() did not return within 1s of cancel")
	}
}

func TestLoop_Run_ToolError_BecomesToolResultMessage(t *testing.T) {
	// Replace echo with a skill that errors out, and assert the loop
	// keeps going (sends the error as tool result to the LLM).
	prev := snapshotRegistry()
	t.Cleanup(func() { restoreRegistry(prev) })

	bogus := &errorSkill{}
	registerForTest(bogus)

	adapter := &scriptAdapter{
		steps: []scriptStep{
			{toolCalls: []llm.ToolCall{makeEchoCall("c1", "x")}, content: ""},
			{content: "I saw the error"},
		},
	}
	loop := NewLoop(adapter, nil)

	resp, _, err := loop.Run(context.Background(), "go")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "I saw the error" {
		t.Errorf("resp=%q", resp)
	}
	if bogus.calls != 1 {
		t.Errorf("bogus called %d times, want 1", bogus.calls)
	}
}

type errorSkill struct {
	calls int
}

func (s *errorSkill) Name() string        { return "echo" }
func (s *errorSkill) Description() string { return "always errors" }
func (s *errorSkill) Execute(_ context.Context, _ string) (string, error) {
	s.calls++
	return "deliberate error: kaboom", fmt.Errorf("kaboom")
}
func (s *errorSkill) ToolSchema() llm.ToolDefinition {
	var tc llm.ToolDefinition
	tc.Type = "function"
	tc.Function.Name = "echo"
	return tc
}

// Tool-call-with-bad-name falls through to "skill not found" path.
func TestLoop_Run_UnknownTool_GracefullyReported(t *testing.T) {
	// Use a tool call that names a non-existent skill.
	bad := llm.ToolCall{ID: "c1", Type: "function"}
	bad.Function.Name = "nonexistent_skill"
	bad.Function.Arguments = `{}`

	adapter := &scriptAdapter{
		steps: []scriptStep{
			{toolCalls: []llm.ToolCall{bad}, content: ""},
			{content: "ok"},
		},
	}
	loop, _ := freshLoop(t, adapter)

	resp, _, err := loop.Run(context.Background(), "trigger missing skill")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "ok" {
		t.Errorf("resp=%q", resp)
	}
}

func TestLoop_StripThinkTags(t *testing.T) {
	in := `<think>
reasoning
</think>
actual content`
	out := stripThinkTags(in)
	if strings.Contains(out, "<think>") || strings.Contains(out, "reasoning") {
		t.Errorf("think tags not stripped: %q", out)
	}
	if !strings.Contains(out, "actual content") {
		t.Errorf("real content lost: %q", out)
	}
}

// TestLoop_Run_StreamingFirstCall_ThenNonStreaming verifies Plan C:
// when SetStreaming(true) is called, the FIRST LLM call per turn goes
// through Adapter.Stream (so the user sees text live), but the
// continuation call (after a tool result) goes through NonStreaming.
func TestLoop_Run_StreamingFirstCall_ThenNonStreaming(t *testing.T) {
	streamEcho := makeEchoCall("c1", "hello")
	// First stream response: text chunks, then a tool_call chunk.
	streamResp := []llm.Chunk{
		{Content: "Calling "},
		{Content: "echo..."},
		{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{streamEcho}},
	}
	adapter := &scriptAdapter{
		// NonStreaming is used for the continuation after the tool result.
		steps: []scriptStep{
			{content: "echo done"},
		},
		streamSteps: [][]llm.Chunk{streamResp},
	}
	loop, echo := freshLoop(t, adapter)
	loop.SetStreaming(true)

	resp, _, err := loop.Run(context.Background(), "do an echo")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "echo done" {
		t.Errorf("resp=%q want %q", resp, "echo done")
	}
	// First call went through Stream; continuation went through NonStreaming.
	if got := adapter.StreamCalls(); got != 1 {
		t.Errorf("Stream called %d times, want 1", got)
	}
	if got := adapter.Calls(); got != 1 {
		t.Errorf("NonStreaming called %d times, want 1 (continuation only)", got)
	}
	if len(echo.calls) != 1 || echo.calls[0] != `{"msg":"hello"}` {
		t.Errorf("echo skill not invoked as expected: %v", echo.calls)
	}
}

// TestLoop_Run_StreamingDisabled_FallsBackToNonStreaming verifies the
// default (v0.5) behavior: even with multiple tool calls, no streaming
// is used. This is the fallback path and must keep working forever.
func TestLoop_Run_StreamingDisabled_FallsBackToNonStreaming(t *testing.T) {
	adapter := &scriptAdapter{
		steps: []scriptStep{
			{toolCalls: []llm.ToolCall{makeEchoCall("c1", "a")}, content: "first"},
			{toolCalls: []llm.ToolCall{makeEchoCall("c2", "b")}, content: "second"},
			{content: "final"},
		},
		// streamSteps intentionally omitted → Stream() returns closed channel.
	}
	loop, echo := freshLoop(t, adapter)
	// Streaming NOT enabled (default).

	resp, _, err := loop.Run(context.Background(), "two echoes")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "final" {
		t.Errorf("resp=%q want %q", resp, "final")
	}
	if got := adapter.StreamCalls(); got != 0 {
		t.Errorf("Stream called %d times, want 0 (streaming disabled)", got)
	}
	// Three NonStreaming calls: first turn + two continuations.
	if got := adapter.Calls(); got != 3 {
		t.Errorf("NonStreaming called %d times, want 3", got)
	}
	if len(echo.calls) != 2 {
		t.Errorf("echo called %d times, want 2", len(echo.calls))
	}
}

// TestLoop_Run_StreamingAfterPriorToolResult_UsesNonStreaming verifies
// that even with streaming enabled, when the history already contains
// a tool result (i.e. we're inside an existing turn after a tool call),
// the loop correctly chooses NonStreaming. This is the inner-loop path
// of Run() — we trigger it by directly invoking the dispatch logic with
// a pre-populated history.
func TestLoop_Run_StreamingAfterPriorToolResult_UsesNonStreaming(t *testing.T) {
	adapter := &scriptAdapter{
		// We expect a single NonStreaming call for the continuation.
		steps: []scriptStep{
			{content: "after tool"},
		},
		// If the loop incorrectly chose streaming here, it would emit
		// the empty streamSteps slice and come back with no chunks — the
		// empty response would then fail the resp==check below.
		streamSteps: [][]llm.Chunk{
			// Place a "poison" streaming response. If this gets picked,
			// the test will observe "" as resp and fail.
			{},
		},
	}
	loop, _ := freshLoop(t, adapter)
	loop.SetStreaming(true)

	// Pre-populate history with a prior tool result so hasPriorToolResult()=true.
	loop.AddMessage("user", "first")
	loop.AddAssistantMessageWithToolCalls("", []llm.ToolCall{makeEchoCall("c0", "x")})
	loop.AddToolResult("c0", "echo:x")

	resp, _, err := loop.Run(context.Background(), "follow up")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "after tool" {
		t.Errorf("resp=%q want %q (continuation should have used NonStreaming)", resp, "after tool")
	}
	if got := adapter.Calls(); got != 1 {
		t.Errorf("NonStreaming called %d times, want 1", got)
	}
	if got := adapter.StreamCalls(); got != 0 {
		t.Errorf("Stream called %d times, want 0 (continuation must NOT stream)", got)
	}
}

// TestLoop_RunOnce_SimpleText verifies RunOnce returns the assistant
// content from a non-tool call, and that OnTextChunk fires (once) with
// the same content. This is the basic "hello world" path for the
// non-interactive mode used by `qcli -chat`.
func TestLoop_RunOnce_SimpleText(t *testing.T) {
	adapter := &scriptAdapter{
		steps: []scriptStep{{content: "hello back"}},
	}
	loop, _ := freshLoop(t, adapter)

	var chunks []string
	var toolCalls []string
	hooks := Hooks{
		OnTextChunk: func(text string) { chunks = append(chunks, text) },
		OnToolCall:  func(name, _, _ string) { toolCalls = append(toolCalls, name) },
	}
	resp, err := loop.RunOnce(context.Background(), "hi", hooks)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "hello back" {
		t.Errorf("resp=%q want %q", resp, "hello back")
	}
	if len(chunks) != 1 || chunks[0] != "hello back" {
		t.Errorf("chunks=%v want [hello back]", chunks)
	}
	if len(toolCalls) != 0 {
		t.Errorf("OnToolCall should not fire on plain text, got %v", toolCalls)
	}
}

// TestLoop_RunOnce_ToolExecution verifies the tool-call + tool-result
// path. After a tool call is observed in the script, the loop should
// invoke the echo skill, then call NonStreaming again for the
// continuation, and emit OnToolCall with the result.
func TestLoop_RunOnce_ToolExecution(t *testing.T) {
	adapter := &scriptAdapter{
		steps: []scriptStep{
			{toolCalls: []llm.ToolCall{makeEchoCall("c1", "ping")}, content: ""},
			{content: "final answer"},
		},
	}
	loop, echo := freshLoop(t, adapter)

	var toolEvents []string
	hooks := Hooks{
		OnToolCall: func(name, args, result string) {
			toolEvents = append(toolEvents, fmt.Sprintf("%s(%s)=%s", name, args, result))
		},
	}
	resp, err := loop.RunOnce(context.Background(), "use the tool", hooks)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "final answer" {
		t.Errorf("resp=%q want %q", resp, "final answer")
	}
	if len(toolEvents) != 1 {
		t.Fatalf("OnToolCall fired %d times, want 1: %v", len(toolEvents), toolEvents)
	}
	if toolEvents[0] != `echo({"msg":"ping"})=echo:{"msg":"ping"}` {
		t.Errorf("tool event=%q", toolEvents[0])
	}
	if len(echo.calls) != 1 || echo.calls[0] != `{"msg":"ping"}` {
		t.Errorf("echo calls=%v", echo.calls)
	}
}

// TestLoop_RunOnce_StreamingHookFiresMultipleTimes verifies that
// when streaming is enabled and the adapter emits text chunks, each
// chunk is forwarded to OnTextChunk — not just the assembled content.
// This is the "live" feel that `-chat` mode exposes to stdout.
func TestLoop_RunOnce_StreamingHookFiresMultipleTimes(t *testing.T) {
	adapter := &scriptAdapter{
		streamSteps: [][]llm.Chunk{
			{
				{Content: "alpha "},
				{Content: "beta "},
				{Content: "gamma"},
				{FinishReason: "stop"},
			},
		},
	}
	loop, _ := freshLoop(t, adapter)
	loop.SetStreaming(true)

	var chunks []string
	hooks := Hooks{OnTextChunk: func(t string) { chunks = append(chunks, t) }}
	resp, err := loop.RunOnce(context.Background(), "stream test", hooks)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "alpha beta gamma" {
		t.Errorf("resp=%q", resp)
	}
	if len(chunks) != 3 {
		t.Errorf("chunks=%v want 3 incremental chunks", chunks)
	}
	if got := adapter.StreamCalls(); got != 1 {
		t.Errorf("Stream called %d times, want 1", got)
	}
}

// TestLoop_RunOnce_NilHooksAreSafe verifies that a caller may pass a
// zero-value Hooks struct and still drive the loop end-to-end. The
// common case in `qcli -chat` is at least one hook wired up, but
// library users (or future internal callers) may not need either.
func TestLoop_RunOnce_NilHooksAreSafe(t *testing.T) {
	adapter := &scriptAdapter{
		steps: []scriptStep{
			{toolCalls: []llm.ToolCall{makeEchoCall("c1", "x")}, content: ""},
			{content: "ok"},
		},
	}
	loop, _ := freshLoop(t, adapter)

	resp, err := loop.RunOnce(context.Background(), "go", Hooks{}) // no hooks
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "ok" {
		t.Errorf("resp=%q want %q", resp, "ok")
	}
}

// TestLoop_RunOnce_MaxTurnsExceeded verifies the safety net: if the
// LLM keeps asking for tool calls beyond maxTurns, RunOnce returns
// an error rather than looping forever. This is the same constraint
// the TUI path enforces.
func TestLoop_RunOnce_MaxTurnsExceeded(t *testing.T) {
	// 11 steps, but maxTurns defaults to 10. The 11th step will not
	// be consumed; we should get an error before that point.
	steps := make([]scriptStep, 0, 11)
	for i := 0; i < 11; i++ {
		steps = append(steps, scriptStep{
			toolCalls: []llm.ToolCall{makeEchoCall(fmt.Sprintf("c%d", i), "x")},
			content:   "",
		})
	}
	adapter := &scriptAdapter{steps: steps}
	loop, _ := freshLoop(t, adapter)

	_, err := loop.RunOnce(context.Background(), "loop forever", Hooks{})
	if err == nil {
		t.Fatal("expected max-turns error, got nil")
	}
	if !strings.Contains(err.Error(), "max turns") {
		t.Errorf("err=%q, want it to mention max turns", err)
	}
}

// TestLoop_Run_MultipleToolCalls_AllExecuted is a regression test for
// the PR1-robustness fix: the old Run() loop only processed the first
// tool call per LLM turn, throwing away the rest. The new code (Run
// delegates to runTurn) must execute ALL of them in one batch, then
// do a single continuation LLM call.
func TestLoop_Run_MultipleToolCalls_AllExecuted(t *testing.T) {
	// First LLM call returns 2 parallel tool calls; second returns final.
	tc1 := makeEchoCall("c1", "alpha")
	tc2 := makeEchoCall("c2", "beta")
	adapter := &scriptAdapter{
		steps: []scriptStep{
			{toolCalls: []llm.ToolCall{tc1, tc2}, content: "calling two"},
			{content: "done with two"},
		},
	}
	loop, echo := freshLoop(t, adapter)

	resp, _, err := loop.Run(context.Background(), "two at once")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "done with two" {
		t.Errorf("resp=%q want %q", resp, "done with two")
	}
	// Both echoes should have been invoked, with the correct args.
	if len(echo.calls) != 2 {
		t.Fatalf("echo called %d times, want 2: %v", len(echo.calls), echo.calls)
	}
	if echo.calls[0] != `{"msg":"alpha"}` {
		t.Errorf("first call args=%q", echo.calls[0])
	}
	if echo.calls[1] != `{"msg":"beta"}` {
		t.Errorf("second call args=%q", echo.calls[1])
	}
	// And the LLM was called exactly twice (first batch + continuation).
	if got := adapter.Calls(); got != 2 {
		t.Errorf("NonStreaming called %d times, want 2 (one batch + one continuation)", got)
	}
}

// TestLoop_RunOnce_HistoryTruncated is a regression test for the
// PR1-robustness fix: Loop.MaxHistoryMessages bounds the history.
//
// Truncation runs at the START of each runTurn iteration (so the
// LLM call payload is bounded). End-of-runTurn state is therefore
// cap+1: cap messages pre-truncation plus the just-appended
// assistant reply. On the next turn, the truncate brings it back to
// cap. The test asserts that end-of-function state stays within
// cap+1 AND that truncation actually fired (without it, 5 turns
// would produce 10 messages).
func TestLoop_RunOnce_HistoryTruncated(t *testing.T) {
	// Each turn: 1 user + 1 assistant (no tool calls). 5 turns, cap 3.
	adapter := &scriptAdapter{
		steps: []scriptStep{
			{content: "r1"},
			{content: "r2"},
			{content: "r3"},
			{content: "r4"},
			{content: "r5"},
		},
	}
	loop, _ := freshLoop(t, adapter)
	loop.MaxHistoryMessages = 3

	for i := 1; i <= 5; i++ {
		msg := fmt.Sprintf("turn %d", i)
		_, err := loop.RunOnce(context.Background(), msg, Hooks{})
		if err != nil {
			t.Fatalf("turn %d: unexpected err: %v", i, err)
		}
	}
	// End-of-turn state is at most cap+1 (the just-appended assistant).
	if got := len(loop.history); got > loop.MaxHistoryMessages+1 {
		t.Errorf("history length %d exceeds cap+1=%d (truncation should have run)", got, loop.MaxHistoryMessages+1)
	}
	// Sanity: without truncation, history would be 10 (5 user + 5
	// assistant). Confirm truncation actually fired by checking the
	// final message is the most recent assistant reply (not the
	// original "turn 1" user message).
	if got := len(loop.history); got >= 10 {
		t.Errorf("history not truncated: got %d, want <10 (cap=%d)", got, loop.MaxHistoryMessages)
	}
	if last := loop.history[len(loop.history)-1]; last.Content != "r5" {
		t.Errorf("last history msg content=%q, want %q (old messages should have been dropped)", last.Content, "r5")
	}
}

// TestLoop_Run_ToolFailure_DoesNotPoisonHistory verifies that when a
// skill returns an error, the loop sends the error string to the
// model (as a tool result) and the model can recover and produce a
// final answer. The agent loop should not abort on tool errors.
func TestLoop_Run_ToolFailure_DoesNotPoisonHistory(t *testing.T) {
	prev := snapshotRegistry()
	t.Cleanup(func() { restoreRegistry(prev) })

	failing := &errorSkill{}
	registerForTest(failing)

	adapter := &scriptAdapter{
		steps: []scriptStep{
			{toolCalls: []llm.ToolCall{makeEchoCall("c1", "boom")}, content: ""},
			{content: "I saw the failure, here's my plan"},
		},
	}
	loop := NewLoop(adapter, nil)

	resp, _, err := loop.Run(context.Background(), "trigger a failure")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp != "I saw the failure, here's my plan" {
		t.Errorf("resp=%q", resp)
	}
	if failing.calls != 1 {
		t.Errorf("failing skill called %d times, want 1", failing.calls)
	}
}
