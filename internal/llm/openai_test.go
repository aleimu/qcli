package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// silentLogger discards all output, suitable for test code.
func silentLogger() *loggerStub { return &loggerStub{} }

type loggerStub struct{}

func (l *loggerStub) Debug(_, _ string) {}
func (l *loggerStub) Info(_, _ string)  {}
func (l *loggerStub) Result(_, _ string) {}
func (l *loggerStub) InfoStdout(_, _ string) {}
func (l *loggerStub) StreamWrite(_ string) {}

// newTestServer starts a server that responds to POST /chat/completions
// using the supplied responder. It records each request body so tests
// can assert on the wire format. Returns the server and a function to
// fetch the most recent request body.
func newTestServer(t *testing.T, resp http.HandlerFunc) (*httptest.Server, func() []byte) {
	t.Helper()
	var lastBody atomic.Value
	lastBody.Store([]byte{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastBody.Store(body)
		resp(w, r)
	}))
	return srv, func() []byte {
		v := lastBody.Load()
		if v == nil {
			return nil
		}
		return v.([]byte)
	}
}

func TestOpenAI_NonStreaming_HappyText(t *testing.T) {
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"x","choices":[{
				"index":0,"message":{"role":"assistant","content":"hello back"},
				"finish_reason":"stop"
			}],
			"usage":{}
		}`)
	})
	defer srv.Close()

	// Need to bypass nil logger check; supply a stub.
	a := NewOpenAIAdapter("test-key", "test-model", srv.URL, nil)
	// The constructor only stores fields, so logger is nil. The adapter
	// tolerates nil logger; inject one anyway by using the unexported
	// field via a small wrapper.
	a.logger = nil
	calls, content, err := a.NonStreaming(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("expected no tool_calls, got %d", len(calls))
	}
	if content != "hello back" {
		t.Errorf("content=%q, want %q", content, "hello back")
	}
}

func TestOpenAI_NonStreaming_WithToolCall(t *testing.T) {
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"x","choices":[{
				"index":0,
				"message":{
					"role":"assistant",
					"content":"",
					"tool_calls":[{
						"id":"call_abc_1",
						"type":"function",
						"function":{"name":"shell","arguments":"{\"command\":\"ls\"}"}
					}]
				},
				"finish_reason":"tool_calls"
			}],
			"usage":{}
		}`)
	})
	defer srv.Close()

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	calls, content, err := a.NonStreaming(context.Background(), nil, []ToolDefinition{
		{
			Type: "function",
			Function: struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Parameters  any    `json:"parameters"`
			}{
				Name: "shell",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{"type": "string"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if content != "" {
		t.Errorf("expected empty content, got %q", content)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 tool_call, got %d", len(calls))
	}
	tc := calls[0]
	if tc.ID != "call_abc_1" {
		t.Errorf("id=%q want %q", tc.ID, "call_abc_1")
	}
	if tc.Function.Name != "shell" {
		t.Errorf("name=%q want %q", tc.Function.Name, "shell")
	}
	if tc.Function.Arguments != `{"command":"ls"}` {
		t.Errorf("args=%q", tc.Function.Arguments)
	}
}

func TestOpenAI_NonStreaming_HTTP500(t *testing.T) {
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		fmt.Fprint(w, `{"error":{"type":"server_error","message":"boom"}}`)
	})
	defer srv.Close()

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	_, _, err := a.NonStreaming(context.Background(), nil, nil)
	if err == nil {
		t.Fatal("expected error on HTTP 500")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("err=%v should mention status code", err)
	}
}

func TestOpenAI_NonStreaming_NestedToolCall_WireFormat(t *testing.T) {
	// REGRESSION TEST for the bug fixed in commit 8cd33f2.
	// A user message is sent with an assistant message that contains
	// a tool_calls array. The server-side serialization must use the
	// nested shape {function:{name, arguments}} — NOT the flat shape
	// {name, arguments} — or strict providers (MiniMax) reject the
	// second turn with HTTP 500.
	srv, getBody := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"choices":[{
				"index":0,
				"message":{"role":"assistant","content":"ok"},
				"finish_reason":"stop"
			}]
		}`)
	})
	defer srv.Close()

	// Build an assistant message carrying a tool call. This is the
	// path the agent loop takes when continuing after a tool result.
	var tc ToolCall
	tc.ID = "call_xyz_1"
	tc.Type = "function"
	tc.Function.Name = "shell"
	tc.Function.Arguments = `{"command":"ls"}`

	msgs := []Message{
		{Role: "system", Content: "you are helpful"},
		{Role: "user", Content: "list files"},
		{Role: "assistant", Content: "", ToolCalls: []ToolCall{tc}},
		{Role: "tool", ToolCallID: "call_xyz_1", Content: "file1\nfile2"},
	}

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	if _, _, err := a.NonStreaming(context.Background(), msgs, nil); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}

	body := getBody()
	var got struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal request body: %v\nbody=%s", err, body)
	}
	if len(got.Messages) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(got.Messages))
	}
	assistant := got.Messages[2]
	if assistant["role"] != "assistant" {
		t.Fatalf("3rd message role=%v", assistant["role"])
	}

	// CRITICAL: tool_calls[0] must have the nested `function` object.
	tcs, ok := assistant["tool_calls"].([]any)
	if !ok {
		t.Fatalf("tool_calls missing or wrong type: %T", assistant["tool_calls"])
	}
	if len(tcs) != 1 {
		t.Fatalf("expected 1 tool_call, got %d", len(tcs))
	}
	t0, ok := tcs[0].(map[string]any)
	if !ok {
		t.Fatalf("tool_call[0] is %T, not object", tcs[0])
	}

	// Must have id, type, AND a nested function object.
	if _, ok := t0["id"]; !ok {
		t.Error("tool_call[0].id missing")
	}
	if t0["type"] != "function" {
		t.Errorf("tool_call[0].type=%v, want \"function\"", t0["type"])
	}
	fn, ok := t0["function"].(map[string]any)
	if !ok {
		t.Fatalf("tool_call[0].function missing or wrong type: %T (this is the bug)", t0["function"])
	}
	if fn["name"] != "shell" {
		t.Errorf("function.name=%v, want \"shell\"", fn["name"])
	}
	if fn["arguments"] != `{"command":"ls"}` {
		t.Errorf("function.arguments=%v", fn["arguments"])
	}

	// And the tool message must use tool_call_id (not id).
	tool := got.Messages[3]
	if tool["role"] != "tool" {
		t.Fatalf("4th role=%v", tool["role"])
	}
	if tool["tool_call_id"] != "call_xyz_1" {
		t.Errorf("tool_call_id=%v", tool["tool_call_id"])
	}
}

func TestOpenAI_Stream_SSEBasicText(t *testing.T) {
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{"content":" there"}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			``,
			`data: [DONE]`,
			``,
		}
		for _, c := range chunks {
			fmt.Fprintln(w, c)
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	defer srv.Close()

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ch, cancelStream, err := a.Stream(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelStream()

	var got string
	deadline := time.After(1500 * time.Millisecond)
	for {
		select {
		case chunk, ok := <-ch:
			if !ok {
				if got != "hi there" {
					t.Errorf("got %q, want %q", got, "hi there")
				}
				return
			}
			got += chunk.Content
		case <-deadline:
			t.Fatal("stream did not close in time")
		}
	}
}

// TestOpenAI_Stream_TextEmittedIncrementally verifies that text chunks
// arrive on the channel as soon as the server flushes them — NOT in one
// blob after the stream ends. This is the test that proves the agent
// loop can deliver "live" streaming text to the user.
func TestOpenAI_Stream_TextEmittedIncrementally(t *testing.T) {
	// The server holds back the [DONE] until the test has consumed
	// 3 text chunks. This guarantees the chunks are emitted live.
	holdDone := make(chan struct{})
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"choices":[{"delta":{"content":"one "}}]}`,
			`data: {"choices":[{"delta":{"content":"two "}}]}`,
			`data: {"choices":[{"delta":{"content":"three"}}]}`,
		}
		for _, c := range chunks {
			fmt.Fprintln(w, c)
			fmt.Fprintln(w, "")
			flusher.Flush()
			time.Sleep(30 * time.Millisecond)
		}
		// Wait until the test has confirmed it received all three
		// chunks before sending [DONE]. The test signals via close.
		<-holdDone
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w, "")
		flusher.Flush()
	})
	defer srv.Close()

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ch, cancelStream, err := a.Stream(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelStream()

	var assembled string
	for i := 0; i < 3; i++ {
		select {
		case chunk, ok := <-ch:
			if !ok {
				t.Fatalf("channel closed early at chunk %d", i)
			}
			assembled += chunk.Content
		case <-time.After(1 * time.Second):
			t.Fatalf("chunk %d not received in time", i)
		}
	}
	// Now release [DONE].
	close(holdDone)

	if assembled != "one two three" {
		t.Errorf("assembled=%q, want %q", assembled, "one two three")
	}

	// Drain the final chunk(s) and channel close.
	for {
		_, ok := <-ch
		if !ok {
			return
		}
	}
}

// TestOpenAI_Stream_ToolCallArgumentsAccumulated verifies that
// fragmented function.arguments are concatenated across SSE chunks and
// emitted as a single complete tool_call AFTER the [DONE] marker.
func TestOpenAI_Stream_ToolCallArgumentsAccumulated(t *testing.T) {
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_x1","function":{"name":"shell","arguments":"{\""}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"command\""}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":":\"ls\""}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			fmt.Fprintln(w, c)
			fmt.Fprintln(w, "")
			flusher.Flush()
		}
	})
	defer srv.Close()

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ch, cancelStream, err := a.Stream(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelStream()

	// Collect all chunks until the channel closes.
	var toolCallChunk *Chunk
	for chunk := range ch {
		if len(chunk.ToolCalls) > 0 {
			cc := chunk
			toolCallChunk = &cc
		}
	}
	if toolCallChunk == nil {
		t.Fatal("expected a tool_calls chunk but never got one")
	}
	if len(toolCallChunk.ToolCalls) != 1 {
		t.Fatalf("got %d tool_calls, want 1", len(toolCallChunk.ToolCalls))
	}
	tc := toolCallChunk.ToolCalls[0]
	if tc.ID != "call_x1" {
		t.Errorf("id=%q", tc.ID)
	}
	if tc.Function.Name != "shell" {
		t.Errorf("name=%q", tc.Function.Name)
	}
	wantArgs := `{"command":"ls"}`
	if tc.Function.Arguments != wantArgs {
		t.Errorf("args=%q, want %q", tc.Function.Arguments, wantArgs)
	}
	if toolCallChunk.FinishReason != "tool_calls" {
		t.Errorf("finish=%q, want tool_calls", toolCallChunk.FinishReason)
	}
}

// TestOpenAI_Stream_CancelMidStream verifies that cancelling the ctx
// causes the streaming goroutine to exit and close the channel within
// 200ms — even if the server is still writing data.
func TestOpenAI_Stream_CancelMidStream(t *testing.T) {
	// Server writes 1 chunk then blocks forever.
	gate := make(chan struct{})
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"hello"}}]}`)
		fmt.Fprintln(w, "")
		flusher.Flush()
		<-gate
	})
	defer srv.Close()
	defer close(gate)

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())

	ch, cancelStream, err := a.Stream(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelStream()

	// Consume the first chunk.
	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatal("channel closed before cancel")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("no first chunk within 1s")
	}

	// Now cancel and assert the channel closes within 200ms.
	cancel()
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return // success
			}
		case <-deadline:
			t.Fatal("stream did not close within 200ms of cancel")
		}
	}
}

// TestOpenAI_NonStreaming_RetriesOn429 verifies PR1-robustness: a
// 429 (rate limited) response triggers one backoff-and-retry, and the
// successful retry is what the caller sees.
func TestOpenAI_NonStreaming_RetriesOn429(t *testing.T) {
	var calls atomic.Int32
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"type":"rate_limit","message":"slow down"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"choices":[{"index":0,"message":{"role":"assistant","content":"after-retry"},"finish_reason":"stop"}]
		}`)
	})
	defer srv.Close()

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	// Shorten the backoff so the test is quick (override the field
	// to keep this independent of production timings).
	origDelays := retryDelays
	retryDelays = [...]time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	t.Cleanup(func() { retryDelays = origDelays })

	_, content, err := a.NonStreaming(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("expected retry to succeed, got err: %v", err)
	}
	if content != "after-retry" {
		t.Errorf("content=%q, want %q", content, "after-retry")
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("server saw %d calls, want 2 (1 failed + 1 retried)", got)
	}
}

// TestOpenAI_NonStreaming_RespectsTimeout verifies PR1-robustness: the
// adapter uses a per-request http.Client with a finite timeout. A
// stalled server must surface as a timeout error, not a hang.
//
// doWithRetry retries up to len(retryDelays)+1 times on transient
// errors, so a stalled server may consume N timeout windows. We
// shorten both the client timeout AND the retry backoff so the test
// stays quick.
func TestOpenAI_NonStreaming_RespectsTimeout(t *testing.T) {
	gate := make(chan struct{})
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Hold the connection until the gate is released by the test's
		// deferred close(gate). This forces the client to time out
		// (its body never completes).
		<-gate
	})
	// Defer LIFO: srv.Close must run AFTER the gate is closed, otherwise
	// srv.Close blocks waiting for the handler to return.
	defer srv.Close()
	defer close(gate)

	a := NewOpenAIAdapter("k", "m", srv.URL, nil)
	// Short client timeout and zero backoff between retries so the
	// total elapsed is dominated by 3 × client.Timeout.
	a.client = &http.Client{Timeout: 300 * time.Millisecond}
	origDelays := retryDelays
	retryDelays = [...]time.Duration{0, 0}
	t.Cleanup(func() { retryDelays = origDelays })

	start := time.Now()
	_, _, err := a.NonStreaming(context.Background(), nil, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	// 3 attempts × 300ms = 900ms worst case, plus slack for goroutine
	// scheduling. Hard upper bound of 2s catches "no timeout" bugs.
	if elapsed > 2*time.Second {
		t.Errorf("elapsed=%s, expected <= 2s (3 attempts × 300ms timeout)", elapsed)
	}
	if elapsed < 200*time.Millisecond {
		t.Errorf("elapsed=%s, expected >= 200ms (timeout should actually fire)", elapsed)
	}
}
