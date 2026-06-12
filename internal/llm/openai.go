package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/example/qcli/internal/logging"
)

// Default HTTP timeouts. Without these, http.DefaultClient has Timeout=0
// (no timeout) — a stalled SSE connection can hang forever.
const defaultRequestTimeout = 60 * time.Second

// retryDelays is the backoff schedule for transient HTTP errors
// (429, 502, 503, 504). Index = retry number; len(retryDelays) means
// at most len(retryDelays) retries after the first attempt.
var retryDelays = [...]time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}

// OpenAIAdapter uses standard net/http to call OpenAI-compatible APIs.
type OpenAIAdapter struct {
	apiKey  string
	model   string
	baseURL string
	logger  *logging.Logger
	// client is the *http.Client used for all requests. Tests can
	// replace it to point at an httptest.Server. The default has a
	// 60s overall timeout — http.DefaultClient has no timeout, which
	// is a footgun for SSE streams.
	client *http.Client
}

// NewOpenAIAdapter creates an OpenAI-compatible adapter.
func NewOpenAIAdapter(apiKey, model, baseURL string, logger *logging.Logger) *OpenAIAdapter {
	return &OpenAIAdapter{
		apiKey:  apiKey,
		model:   model,
		baseURL: baseURL,
		logger:  logger,
		client:  &http.Client{Timeout: defaultRequestTimeout},
	}
}

// isRetryableStatus reports whether the given HTTP status code should
// trigger a backoff-and-retry. The codes here are the ones a healthy
// LLM provider commonly returns when it briefly hiccups: rate limit
// (429) and gateway overload (502/503/504). 5xx in the 500/501/505+
// range are typically bugs and aren't retried.
func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// doWithRetry executes the given request with backoff retry on
// transient HTTP errors. It is the NonStreaming path's choke point —
// Stream is not retried because partial SSE responses are not
// idempotent and resuming mid-stream is out of scope.
//
// The provided req is consumed on first use; a clone is made for each
// retry so the original request body can be re-read.
func (a *OpenAIAdapter) doWithRetry(ctx context.Context, req *http.Request) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt <= len(retryDelays); attempt++ {
		if attempt > 0 {
			// Honor ctx cancellation between retries.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryDelays[attempt-1]):
			}
			if a.logger != nil {
				a.logger.Debug("OPENAI", fmt.Sprintf("retry %d/%d after backoff", attempt, len(retryDelays)))
			}
		}
		// Clone the request so the body is re-readable on retry.
		// We must construct a fresh Reader from the original body
		// each time.
		var bodyBytes []byte
		if req.Body != nil {
			var err error
			bodyBytes, err = io.ReadAll(req.Body)
			if err != nil {
				return nil, fmt.Errorf("read request body: %w", err)
			}
			_ = req.Body.Close()
		}
		clone := req.Clone(ctx)
		if bodyBytes != nil {
			clone.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}

		resp, err := a.client.Do(clone)
		if err != nil {
			lastErr = err
			// Network errors are retryable (ctx.Canceled is not).
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		// Got a response. Decide whether to retry.
		if isRetryableStatus(resp.StatusCode) {
			// Drain the body so the connection can be reused.
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
			continue
		}
		return resp, nil
	}
	return nil, fmt.Errorf("giving up after %d attempts: %w", len(retryDelays)+1, lastErr)
}

func (a *OpenAIAdapter) Name() string { return "openai" }

// NonStreaming sends a non-streaming request and returns complete tool calls.
// This avoids the SSE race condition where arguments are still streaming when
// we detect tool_calls and cancel the request.
func (a *OpenAIAdapter) NonStreaming(ctx context.Context, messages []Message, tools []ToolDefinition) ([]ToolCall, string, error) {
	reqBody := map[string]any{
		"model":    a.model,
		"messages": messages,
	}
	if len(tools) > 0 {
		reqTools := make([]map[string]any, len(tools))
		for i, td := range tools {
			params, ok := td.Function.Parameters.(map[string]any)
			if !ok {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			reqTools[i] = map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        td.Function.Name,
					"description": td.Function.Description,
					"parameters": params,
				},
			}
		}
		reqBody["tools"] = reqTools
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, "", err
	}

	if a.logger != nil {
		js := string(bodyBytes)
		if len(js) > 800 {
			js = js[:800] + "...[truncated]"
		}
		a.logger.Debug("OPENAI", fmt.Sprintf("request body: %s", js))
	}

	url := a.baseURL
	if url == "" {
		url = "https://api.openai.com/v1"
	}
	url += "/chat/completions"

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.apiKey)

	if a.logger != nil {
		a.logger.Debug("OPENAI", fmt.Sprintf("POST model=%s tools=%d", a.model, len(tools)))
	}

	resp, err := a.doWithRetry(ctx, req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		if a.logger != nil {
			a.logger.Debug("OPENAI", fmt.Sprintf("NonStreaming HTTP %d: %s", resp.StatusCode, string(body)))
		}
		return nil, "", fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	// Read full response body for debugging
	fullBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	if a.logger != nil {
		s := string(fullBody)
		if len(s) > 500 {
			s = s[:500] + "..."
		}
		a.logger.Debug("OPENAI", fmt.Sprintf("NonStreaming response body: %s", s))
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(fullBody, &raw); err != nil {
		if a.logger != nil {
			a.logger.Debug("OPENAI", fmt.Sprintf("JSON unmarshal error: %v", err))
		}
		return nil, "", err
	}

	// Unmarshal choices. Don't silently swallow unmarshal errors
	// here — a malformed choices array means the response shape is
	// wrong and we should bubble that up (PR1-robustness).
	var choices []map[string]any
	if rawChoices, ok := raw["choices"]; ok {
		if err := json.Unmarshal(rawChoices, &choices); err != nil {
			if a.logger != nil {
				a.logger.Debug("OPENAI", fmt.Sprintf("choices unmarshal error: %v", err))
			}
			return nil, "", fmt.Errorf("unmarshal choices: %w", err)
		}
	}

	var content string
	var toolCalls []ToolCall
	if len(choices) > 0 {
		choice := choices[0]
		if msg, ok := choice["message"].(map[string]any); ok {
			if c, ok := msg["content"].(string); ok {
				content = c
			}
			if tcData, ok := msg["tool_calls"].([]any); ok {
				for _, tcRaw := range tcData {
					if tc, ok := tcRaw.(map[string]any); ok {
						tcItem := ToolCall{Type: "function"}
						if id, ok := tc["id"].(string); ok {
							tcItem.ID = id
						}
						if fn, ok := tc["function"].(map[string]any); ok {
							if name, ok := fn["name"].(string); ok {
								tcItem.Function.Name = name
							}
							if args, ok := fn["arguments"].(string); ok {
								tcItem.Function.Arguments = args
							}
						}
						toolCalls = append(toolCalls, tcItem)
					}
				}
			}
		}
	}

	return toolCalls, content, nil
}

// Stream implements Adapter.Stream using standard net/http + SSE.
// Tool calls are accumulated across all SSE chunks before returning,
// avoiding the race condition of cancelling mid-stream.
func (a *OpenAIAdapter) Stream(ctx context.Context, messages []Message, tools []ToolDefinition) (<-chan Chunk, context.CancelFunc, error) {
	reqBody := map[string]any{
		"model":    a.model,
		"messages": messages,
		"stream":   true,
	}
	if len(tools) > 0 {
		reqTools := make([]map[string]any, len(tools))
		for i, td := range tools {
			params, ok := td.Function.Parameters.(map[string]any)
			if !ok {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			reqTools[i] = map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        td.Function.Name,
					"description": td.Function.Description,
					"parameters": params,
				},
			}
		}
		reqBody["tools"] = reqTools
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, nil, err
	}

	url := a.baseURL
	if url == "" {
		url = "https://api.openai.com/v1"
	}
	url += "/chat/completions"

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.apiKey)

	if a.logger != nil {
		a.logger.Debug("OPENAI", fmt.Sprintf("CreateChatCompletionStream model=%s tools=%d", a.model, len(tools)))
	}

	resp, err := a.client.Do(req)
	if err != nil {
		if a.logger != nil {
			a.logger.Debug("OPENAI", fmt.Sprintf("stream error: %v", err))
		}
		return nil, nil, err
	}

	ch := make(chan Chunk, 100)
	cancel := func() {
		resp.Body.Close()
	}

	go func() {
		defer close(ch)
		defer resp.Body.Close()

		// Accumulation state for tool_calls
		var (
			accContent   strings.Builder
			accToolCalls []struct {
				ID, Name, Arguments strings.Builder
			}
		)

		flushToolCalls := func() bool {
			if len(accToolCalls) == 0 {
				return false
			}
			chunk := Chunk{FinishReason: "tool_calls"}
			chunk.ToolCalls = make([]ToolCall, len(accToolCalls))
			for i, acc := range accToolCalls {
				tc := ToolCall{Type: "function"}
				tc.ID = acc.ID.String()
				tc.Function.Name = acc.Name.String()
				tc.Function.Arguments = acc.Arguments.String()
				chunk.ToolCalls[i] = tc
			}
			select {
			case ch <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}

		// Use bufio.Reader.ReadString('\n') instead of bufio.Scanner
		// so we can interleave ctx-cancel checks between reads. Scanner
		// can block forever on a stalled connection; ReadString lets
		// the goroutine react to ESC within one line.
		reader := bufio.NewReaderSize(resp.Body, 1024*1024)

		readLine := func() (string, error) {
			// Non-blocking ctx check before each read.
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			default:
			}
			line, err := reader.ReadString('\n')
			return line, err
		}

		for {
			line, err := readLine()
			if err != nil {
				break
			}
			// Strip trailing newline.
			line = strings.TrimRight(line, "\r\n")
			if len(line) < 6 || !strings.HasPrefix(line, "data: ") {
				continue
			}
			data := line[6:] // strip "data: "
			if data == "[DONE]" {
				break
			}

			var ev struct {
				Choices []struct {
					Index    int `json:"index"`
					Delta    struct {
						Content   string `json:"content"`
						ToolCalls []struct {
							Index int `json:"index"`
							ID    string `json:"id"`
							Function struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
					FinishReason string `json:"finish_reason"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				continue
			}
			if len(ev.Choices) == 0 {
				continue
			}
			choice := ev.Choices[0]

			// Emit text chunks immediately so the user sees the model
			// "thinking" in real time.
			if choice.Delta.Content != "" {
				accContent.WriteString(choice.Delta.Content)
				select {
				case ch <- Chunk{Content: choice.Delta.Content}:
				case <-ctx.Done():
					return
				}
			}

			// Accumulate tool calls across all SSE chunks. Don't
			// break on finish_reason — MiniMax / OpenAI may send
			// finish_reason="tool_calls" while arguments are still
			// being streamed in the next delta.
			for _, tc := range choice.Delta.ToolCalls {
				// Expand accumulator to cover all indices up to this one
				for len(accToolCalls) <= tc.Index {
					accToolCalls = append(accToolCalls, struct {
						ID, Name, Arguments strings.Builder
					}{})
				}
				if tc.ID != "" {
					accToolCalls[tc.Index].ID.WriteString(tc.ID)
				}
				if tc.Function.Name != "" {
					accToolCalls[tc.Index].Name.WriteString(tc.Function.Name)
				}
				if tc.Function.Arguments != "" {
					accToolCalls[tc.Index].Arguments.WriteString(tc.Function.Arguments)
				}
			}
		}

		// Stream ended. Flush whatever we accumulated.
		if !flushToolCalls() {
			return
		}

		// If we had text but no tool_calls, emit a stop chunk.
		if len(accToolCalls) == 0 && accContent.Len() > 0 {
			select {
			case ch <- Chunk{FinishReason: "stop"}:
			case <-ctx.Done():
			}
		}
	}()

	return ch, cancel, nil
}
