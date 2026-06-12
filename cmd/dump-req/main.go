// dump-req is a diagnostic tool that bypasses the TUI and Agent Loop,
// directly constructs hard-coded OpenAI chat completion messages including
// a tool_call + tool_result round trip, and dumps each request/response
// to stdout in full. Run it to see exactly what MiniMax rejects.
//
// Usage:
//   cd qcli
//   go run ./cmd/dump-req
//
// It reads OPENAI_API_KEY / OPENAI_MODEL / OPENAI_BASE_URL (or the values
// in config.yaml) and reproduces a minimal two-turn tool_call sequence.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/example/qcli/internal/config"
	"github.com/example/qcli/internal/llm"
)

const divider = "================================================================"

func main() {
	cfg, _ := config.Load("config.yaml", nil)
	if cfg == nil {
		cfg = &config.Config{}
	}
	// Don't call ApplyFlags — we read provider-specific fields directly below.

	apiKey := cfg.OpenAI.APIKey
	if apiKey == "" {
		apiKey = os.Getenv("OPENAI_API_KEY")
	}
	model := cfg.OpenAI.Model
	if model == "" {
		model = os.Getenv("OPENAI_MODEL")
	}
	if model == "" {
		model = "MiniMax-M2.7-highspeed"
	}
	baseURL := cfg.OpenAI.BaseURL
	if baseURL == "" {
		baseURL = os.Getenv("OPENAI_BASE_URL")
	}
	if baseURL == "" {
		baseURL = "https://api.minimaxi.com/v1"
	}
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "OPENAI_API_KEY not set (config.yaml or env)")
		os.Exit(1)
	}

	fmt.Println(divider)
	fmt.Printf("DUMP-REQ  model=%s  baseURL=%s\n", model, baseURL)
	fmt.Println(divider)

	// Build the schema list (the same way agent.Loop does).
	tools := []llm.ToolDefinition{
		{
			Type: "function",
			Function: struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Parameters  any    `json:"parameters"`
			}{
				Name:        "shell",
				Description: "Execute a shell command on the local system. Use the powershell syntax appropriate for the current OS (Windows).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{
							"type":        "string",
							"description": "The shell command to execute",
						},
					},
					"required": []string{"command"},
				},
			},
		},
	}

	// ---- Turn 1: user asks for tool use ----
	turn1 := []llm.Message{
		{Role: "system", Content: "You are a helpful CLI assistant. You have access to a 'shell' tool. Use it when the user asks you to run a command."},
		{Role: "user", Content: "Run a shell command to list files in the current directory. Use the tool."},
	}
	turn1Resp := doRequest(context.Background(), baseURL, model, apiKey, turn1, tools)
	fmt.Println("\n--- TURN 1 RESPONSE ---")
	fmt.Println(turn1Resp.content)
	fmt.Printf("tool_calls: %d\n", len(turn1Resp.toolCalls))
	for i, tc := range turn1Resp.toolCalls {
		fmt.Printf("  [%d] id=%s name=%s args=%s\n", i, tc.ID, tc.Function.Name, tc.Function.Arguments)
	}

	if len(turn1Resp.toolCalls) == 0 {
		fmt.Println("Model did not call any tool. Stopping.")
		return
	}

	// ---- Turn 2: simulate the tool result, then ask again ----
	toolCall := turn1Resp.toolCalls[0]
	// Simulate the tool result.
	toolResult := "total 8\ndrwxr-xr-x 2 user user 4096 Jun 11 17:00 .\ndrwxr-xr-x 5 user user 4096 Jun 11 16:30 .."

	turn2 := []llm.Message{
		{Role: "system", Content: "You are a helpful CLI assistant. You have access to a 'shell' tool. Use it when the user asks you to run a command."},
		{Role: "user", Content: "Run a shell command to list files in the current directory. Use the tool."},
		// assistant message that contains both content and tool_calls.
		{Role: "assistant", Content: turn1Resp.content, ToolCalls: []llm.ToolCall{toolCall}},
		// tool result message.
		{Role: "tool", ToolCallID: toolCall.ID, Content: toolResult},
	}
	turn2Resp := doRequest(context.Background(), baseURL, model, apiKey, turn2, tools)
	fmt.Println("\n--- TURN 2 RESPONSE ---")
	fmt.Println(turn2Resp.content)
	fmt.Printf("tool_calls: %d\n", len(turn2Resp.toolCalls))
	for i, tc := range turn2Resp.toolCalls {
		fmt.Printf("  [%d] id=%s name=%s args=%s\n", i, tc.ID, tc.Function.Name, tc.Function.Arguments)
	}
	if turn2Resp.err != "" {
		fmt.Printf("ERROR: %s\n", turn2Resp.err)
	}

	fmt.Println(divider)
	fmt.Println("DONE")
}

type resp struct {
	content   string
	toolCalls []llm.ToolCall
	err       string
}

// rawMessage is the wire-format shape that OpenAI / MiniMax actually expect
// for a tool_call inside an assistant message. The nested `function` object
// is required — MiniMax rejects the flat shape with "invalid function
// arguments json string" / "unknown error (1000)".
type rawMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls,omitempty"`
}

// toRaw converts an llm.Message into the wire-format shape.
func toRaw(m llm.Message) rawMessage {
	r := rawMessage{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID}
	for _, tc := range m.ToolCalls {
		var entry struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		}
		entry.ID = tc.ID
		entry.Type = "function"
		entry.Function.Name = tc.Function.Name
		entry.Function.Arguments = tc.Function.Arguments
		r.ToolCalls = append(r.ToolCalls, entry)
	}
	return r
}

func doRequest(ctx context.Context, baseURL, model, apiKey string, messages []llm.Message, tools []llm.ToolDefinition) resp {
	// Convert internal messages to wire-format messages with nested
	// tool_calls[].function structure.
	rawMsgs := make([]rawMessage, len(messages))
	for i, m := range messages {
		rawMsgs[i] = toRaw(m)
	}
	reqBody := map[string]any{
		"model":    model,
		"messages": rawMsgs,
	}
	if len(tools) > 0 {
		reqTools := make([]map[string]any, len(tools))
		for i, td := range tools {
			reqTools[i] = map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        td.Function.Name,
					"description": td.Function.Description,
					"parameters":  td.Function.Parameters,
				},
			}
		}
		reqBody["tools"] = reqTools
	}
	bodyBytes, err := json.MarshalIndent(reqBody, "", "  ")
	if err != nil {
		return resp{err: fmt.Sprintf("marshal: %v", err)}
	}

	fmt.Println("\n" + divider)
	fmt.Printf("REQUEST  messages=%d  tools=%d  body=%d bytes\n", len(messages), len(tools), len(bodyBytes))
	fmt.Println(divider)
	fmt.Println(string(bodyBytes))

	url := strings.TrimRight(baseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(bodyBytes))
	if err != nil {
		return resp{err: fmt.Sprintf("new request: %v", err)}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	client := &http.Client{Timeout: 60 * time.Second}
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return resp{err: fmt.Sprintf("http: %v", err)}
	}
	defer httpResp.Body.Close()

	fullBody, _ := io.ReadAll(httpResp.Body)
	fmt.Println("\n" + divider)
	fmt.Printf("RESPONSE  status=%d  body=%d bytes\n", httpResp.StatusCode, len(fullBody))
	fmt.Println(divider)
	if len(fullBody) < 4096 {
		fmt.Println(string(fullBody))
	} else {
		fmt.Println(string(fullBody[:4096]))
		fmt.Println("... [body truncated for display, full body length:]", len(fullBody))
	}

	if httpResp.StatusCode != 200 {
		return resp{err: fmt.Sprintf("status %d: %s", httpResp.StatusCode, string(fullBody))}
	}

	var raw struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(fullBody, &raw); err != nil {
		return resp{err: fmt.Sprintf("unmarshal: %v", err)}
	}
	if len(raw.Choices) == 0 {
		return resp{err: "no choices in response"}
	}
	out := resp{content: raw.Choices[0].Message.Content}
	for _, tc := range raw.Choices[0].Message.ToolCalls {
		var got llm.ToolCall
		got.ID = tc.ID
		got.Type = "function"
		got.Function.Name = tc.Function.Name
		got.Function.Arguments = tc.Function.Arguments
		out.toolCalls = append(out.toolCalls, got)
	}
	return out
}
