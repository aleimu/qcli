# Tool Call 实现方案

> 文档版本：v0.2
> 更新日期：2026-06-11
> 状态：✅ 已实现

---

## 1. 目标

在 qcli MVP 中实现完整的 ReAct Tool Call 流程：

```
User Input → LLM (带 tools) → 流式响应 →
  若 LLM 请求 tool_call → 执行 Skill → 回填 result → LLM 继续 →
  否则 → 输出最终文本
```

---

## 2. 类型扩展

### llm/types.go

```go
// ToolDefinition 注册给 LLM 的工具签名（OpenAI function calling 格式）
type ToolDefinition struct {
    Type     string `json:"type"` // 固定 "function"
    Function struct {
        Name        string `json:"name"`
        Description string `json:"description"`
        Parameters  any    `json:"parameters"` // JSON Schema object
    } `json:"function"`
}

// ToolCall LLM 请求调用某个工具
type ToolCall struct {
    ID    string `json:"id"`
    Name  string `json:"name"`
    Input string `json:"input"` // 未解析的 JSON 字符串
}

// ToolCallResult 工具执行结果（回填给 LLM）
type ToolCallResult struct {
    ToolCallID string `json:"tool_call_id"`
    Output     string `json:"output"`
}

// Message 扩展，新增 ToolCalls / ToolResults
type Message struct {
    Role        string
    Content     string
    ToolCalls   []ToolCall      // LLM 请求的调用
    ToolResults []ToolCallResult // 执行结果（回填）
}

// Chunk 扩展，新增 ToolCall 字段
type Chunk struct {
    Content  string
    ToolCall *ToolCall // 非 nil = LLM 请求调用工具
}
```

---

## 3. Skill 接口扩展

### skill/skill.go

```go
type Skill interface {
    Name() string
    Description() string
    Execute(ctx context.Context, input json.RawMessage) (string, error)
    // 新增：返回该 Skill 的 OpenAI tool schema
    ToolSchema() llm.ToolDefinition
}
```

---

## 4. Shell Skill 实现

### skill/shell/shell.go

```go
func (s *ShellSkill) ToolSchema() llm.ToolDefinition {
    return llm.ToolDefinition{
        Type: "function",
        Function: struct {
            Name        string `json:"name"`
            Description string `json:"description"`
            Parameters  any    `json:"parameters"`
        }{
            Name:        "shell",
            Description: "Execute a shell command on the local system. Returns stdout and stderr as a single string.",
            Parameters: map[string]any{
                "type": "object",
                "properties": map[string]any{
                    "command": map[string]any{
                        "type":        "string",
                        "description": "The shell command to execute (e.g. 'ls -la', 'git status', 'curl https://api.example.com')",
                    },
                },
                "required": []string{"command"},
            },
        },
    }
}
```

---

## 5. OpenAI Adapter 修改

### openai.go 修改点

#### 5.1 请求体注入 tools

`Stream()` 方法的请求体加上 `tools` 字段：

```go
reqBody, _ := json.Marshal(map[string]interface{}{
    "model":    a.model,
    "messages": buildMessages(msgs),
    "stream":   true,
    "tools":    tools,  // 新增：Skill schemas 列表
})
```

#### 5.2 SSE 解析 tool_calls

OpenAI SSE 中 `tool_calls` 随 `delta` 分片到达：

```
data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"call_xxx","function":{"name":"shell","arguments":"{\"command\""}}]}}]}
```

关键处理：
1. 检测 `Delta.ToolCalls` 是否存在
2. `function.arguments` 可能分片（如 `"{\"co"` → `"mmand\""` → `"\":\"ls`" → `"\"}"`），需逐步拼接
3. 当 `finish_reason === "tool_calls"` 时，发出完整 `Chunk{ToolCall: &ToolCall{...}}`

数据结构：

```go
type streamResp struct {
    Choices []struct {
        Index        int `json:"index"`
        FinishReason string `json:"finish_reason"`
        Delta        struct {
            Role       string `json:"role"`
            Content    string `json:"content"`
            ToolCalls  []struct {
                ID         string `json:"id"`
                Function   struct {
                    Name      string `json:"name"`
                    Arguments string `json:"arguments"` // 分片到达
                } `json:"function"`
            } `json:"tool_calls"`
        } `json:"delta"`
    } `json:"choices"`
}
```

---

## 6. Agent Loop 修改

### agent/loop.go

1. 启动时收集所有已注册 Skill 的 `ToolSchema()`
2. 传给 LLM 请求（注入请求体）
3. 收到 `Chunk{ToolCall: ...}` 后：
   - 从注册表获取 Skill
   - 调用 `Execute()`
   - 将结果追加到 messages（作为 `ToolResult`）
   - 继续循环
4. 收到 `Chunk{Content: ...}` 后：打印到 TUI
5. 流结束后：若没有 tool_call，输出最终文本并退出

流程图：

```
Loop:
    chunks := llm.Stream(ctx, messages + tools)
    for chunk := range chunks:
        if chunk.ToolCall != nil:
            result := skill.Execute(chunk.ToolCall)
            messages += Message{
                Role: "user",  // tool result 实际是 role=tool
                ToolResults: [{ToolCallID: chunk.ToolCall.ID, Output: result}]
            }
            continue  // 继续获取下一个 chunk（LLM 继续生成）
        else:
            print(chunk.Content)
    if no tool_calls in this turn:
        exit
    else:
        goto Loop
```

---

## 7. 文件修改清单

| 文件 | 操作 | 说明 |
|------|------|------|
| `llm/types.go` | 修改 | 新增 ToolDefinition, ToolCall, ToolCallResult；扩展 Message, Chunk |
| `skill/skill.go` | 修改 | Skill 接口新增 `ToolSchema()` 方法 |
| `skill/shell/shell.go` | 修改 | 实现 `ToolSchema()` |
| `skill/registry.go` | 修改 | 新增 `GetSchemas()` 返回所有 Skill 的 schema 列表 |
| `llm/openai.go` | 修改 | 请求体注入 tools；SSE 解析 tool_calls 流 |
| `llm/mock.go` | 修改 | Mock 也支持模拟 tool_call 响应 |
| `agent/loop.go` | 修改 | 收集 schemas；处理 Chunk{ToolCall} 循环 |
| `internal/ui/tui.go` | 可能修改 | 处理 tool_call 时的展示提示 |

---

## 8. 验收标准

- [x] OpenAI adapter 请求体包含 `tools` 字段
- [x] SSE 能正确解析分片的 `tool_calls` arguments
- [x] Shell Skill 有正确的 `ToolSchema()`
- [x] Agent Loop 能执行一次完整的 tool call 流程
- [x] `go build ./cmd/qcli` 编译通过
- [x] Mock provider 能演示 tool call 流程

---

## 9. 设计决策

| 决策 | 理由 |
|------|------|
| `ToolCall.Input` 为 `string` | JSON 字符串由 Skill 自己解析，保持接口简单 |
| arguments 分片拼接在 adapter 层做 | 不把半成品传给 Agent，保证 ToolCall 完整性 |
| Skill schema 用 OpenAI format | 通用格式， Anthropic 预留接口也兼容 |
| `ToolResult` 用 `role=tool` | OpenAI API 要求 tool result 必须以 `role=tool` 消息发送 |
