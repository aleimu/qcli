# qcli 项目进度总结

> 文档版本：v0.7
> 更新日期：2026-06-11
> 状态：**非交互式 `-chat` 模式完成**：单次 turn 跑完退出 stdout，支持流式，可用作冒烟测试；测试 34 用例全过

---

## 1. 项目目标

实现一个最小可用的 AI CLI 工具（Codex 风格），支持：
- Agent Loop / ReAct 模式
- 流式 LLM 输出
- ESC 中断
- Tool Call 完整流程
- 配置文件 / 环境变量 / CLI flag 三级优先级

---

## 2. 项目结构

```
C:\Users\westwell\WorkBuddy\2026-06-11-11-42-13\
├── DESIGN.md           # MVP 设计文档
├── TOOL_CALL_PLAN.md   # Tool Call 详细实现方案
├── PROGRESS.md         # 本文件：项目进度
└── qcli/
    ├── cmd/qcli/main.go
    ├── internal/
    │   ├── agent/loop.go         # 核心 Agent Loop
    │   ├── llm/
    │   │   ├── types.go          # Message, Chunk, ToolCall, ToolDefinition
    │   │   ├── adapter.go        # Adapter 接口 (Stream + NonStreaming)
    │   │   ├── openai.go         # OpenAI adapter（标准库实现）
    │   │   └── mock.go           # Mock adapter
    │   ├── skill/
    │   │   ├── skill.go
    │   │   ├── registry.go
    │   │   ├── shell/shell.go    # shell 命令执行
    │   │   └── file/file.go      # 文件读写
    │   ├── config/config.go
    │   ├── logging/logger.go
    │   └── ui/tui.go
    ├── config.yaml
    └── go.mod / go.sum
```

---

## 3. 已完成

### 3.1 MVP
- [x] 项目结构搭建
- [x] OpenAI 兼容 adapter（标准库 `net/http` + SSE 解析，无第三方依赖）
- [x] Mock adapter
- [x] Skill 系统（注册表 + 接口）
- [x] shell / file 两个内置 Skill
- [x] config.yaml / 环境变量 / CLI flag 三级配置
- [x] TUI（流式展示 + ESC 中断）
- [x] 日志系统（DEBUG / INFO / RESULT，带文件追加/覆盖配置）

### 3.2 Tool Call
- [x] `Message` 类型扩展 `ToolCalls` / `ToolCallID` 字段
- [x] `ToolDefinition` 类型（OpenAI function schema）
- [x] `Skill.ToolSchema()` 接口方法
- [x] `Registry.GetSchemas()` 收集所有 Skill schema
- [x] OpenAI adapter 请求体注入 `tools` 字段
- [x] SSE 流式解析 `tool_calls`（arguments 分片累积）
- [x] `Stream` 和 `NonStreaming` 双方法
- [x] Agent Loop 集成：tool_call → 执行 Skill → 回填 result
- [x] MiniMax 兼容：assistant 消息同时写入 `content` 和 `tool_calls`

### 3.3 已修复的 Bug
- [x] 日志文件 "The file exists" 错误（`O_CREATE | O_WRONLY | 0644` flag 混淆）
- [x] `LogAppend` 配置项（追加/覆盖模式）
- [x] `stripThinkTags()` 移除 `<think>...</think>` 块
- [x] `stripNonASCII()` 清理 PowerShell OEM 输出
- [x] shell skill 输入解析（`parseInput` 统一处理）
- [x] 移除 Unix→PowerShell 命令翻译（让模型自己适配）

---

## 4. 已解决的问题 ✅

### 4.0 P0 hardening (本次) — ESC 真的能取消 + 沙箱 + 测试

#### 4.0.1 ESC 真的能取消

**之前**：`internal/ui/tui.go` 收到 ESC 后立刻 return 到 prompt，但 agent goroutine 还在跑 60s。下次用户输入会和上次的输出交错。**没有 cancel 链**。

**现在**：
- `tui.go:90-127` 每次 turn 创建一个 `turnCtx, cancelTurn := context.WithCancel(ctx)`
- ESC 触发时 `cancelTurn()`，等最多 2s 让 agent goroutine 真的退出
- 超过 2s 打 warning 强退
- agent.Run 把 ctx 传给 NonStreaming 和 skill.Execute，shell 用 `exec.CommandContext` 真能杀子进程

**回归测试**：`TestLoop_Run_CanceledMidFlight` 用 scriptAdapter 的 `blockOn` 通道模拟慢 LLM，cancel 后断言 Run 在 1s 内返回 `context.Canceled`。

#### 4.0.2 Skill 沙箱

**新包** `internal/skill/policy`：
- `PathPolicy` 有 `DenyWriteGlobs` / `AllowWriteGlobs` / `BaseDir`
- 支持 `~` 展开、`**` 任意深度、跨平台路径分隔
- 包级 `policy.Global()` 单例 + `SetGlobal()` 注入
- `CanWrite(absPath)` 和 `Resolve(path)` 是两个核心方法
- `DefaultDenyWrite` 包含 `~/.ssh/**`、`~/.aws/**`、Windows 系统目录、`/etc/**` 等

**file skill 改造**：
- write 路径先 `Resolve()` 拿绝对路径，再 `CanWrite()` 校验
- read 不受限制

**shell skill 改造**：
- `exec.Command` → `exec.CommandContext`（接 ctx 取消）
- `execCmd.Dir` 锁定到 `policy.Global().BaseDir`（防 `cd / && rm -rf`）

**配置接入**：`config.Sandbox` 块 + `cmd/qcli/main.go` 构造 `PathPolicy` 并 `policy.SetGlobal()`。无 sandbox 块时用默认 denylist，配置 `deny_write: []` 可关闭。

**端到端验证**：让 LLM 写 `~/.ssh/qcli-test.txt`，file skill 返回 `sandbox denied: ... matches deny pattern "C:\Users\westwell\.ssh\**"`，模型优雅告知用户。

**回归测试**：`policy_test.go` 8 个用例覆盖 SSH 拦截、Windows 系统目录拦截、/tmp 放行、allow 覆盖 deny、~ 展开、绝对路径不变、** 通配符、SetGlobal(nil) 恢复默认。

#### 4.0.3 测试基线

**0 → 22 个测试**：

| 包 | 文件 | 用例数 | 关键场景 |
|---|---|---|---|
| `internal/agent` | `loop_test.go` | 5 | 多 turn ReAct 快乐路径、cancel 中途、tool 错误传播、未知 skill、`stripThinkTags` |
| `internal/agent` | `testhelpers_test.go` | — | `snapshotRegistry` / `restoreRegistry` / `registerForTest` 测试辅助 |
| `internal/llm` | `openai_test.go` | 5 | 快乐文本、带 tool_call、HTTP 500、**wire 格式回归**、SSE 流 |
| `internal/llm` | `mock_test.go` | 4 | mock 三个分支 + Stream cancel |
| `internal/skill/policy` | `policy_test.go` | 8 | 沙箱全部规则 |

**关键回归测试** `TestOpenAI_NonStreaming_NestedToolCall_WireFormat`：构造 user→assistant(tool_calls)→tool 序列，断言请求体里的 tool_calls[0] 是嵌套 `function.{name, arguments}`（不是扁平）。**这个测试能拦住 8cd33f2 那个 bug 的回归**。

**测试基建**：
- `httptest.NewServer` + `atomic.Value` 抓最近请求体（断言 wire 格式用）
- `scriptAdapter` 可编程 fake，按 step 序列返回 tool_calls/content/err，**支持 `blockOn` 模拟慢 LLM**（cancel 测试用）
- `skill.Unregister()` 解决 registry 全局单例的测试隔离问题

**顺手修了一个 nil 隐患**：`internal/logging/logger.go` 的 `log()` / `InfoStdout()` / `StreamWrite()` 都加了 `if l == nil { return }`，因为测试代码不传 logger。

---

### 4.0.4 Plan C：LLM 混合流式（本次）

**问题**：之前所有 LLM 调用都走 `NonStreaming`，用户必须等请求完整返回才能看到模型输出，体感差。改成全部走 `Stream` 又会引入 SSE 工具调用参数分片的竞态问题。

**方案 C**：**首次 LLM 调用走 SSE（用户实时看到文本流），续接调用（tool result 之后）走 NonStreaming**。理由：
- 首次调用是用户体验的关键：模型"思考"时用户应该看到文字逐字流出。
- 续接调用很短（模型读完 tool result 给一句回复），不需要流式；同时续接调用的 tool_call payload 必须原子获取，否则 tool_calls 分片竞态会让 ReAct 跑不下去。

**实现**：

`internal/agent/loop.go` 新增：
```go
type Loop struct {
    // ... 旧字段 ...
    streaming bool // Plan C 总开关
}

func (l *Loop) SetStreaming(on bool)       // 切换开关
func (l *Loop) hasPriorToolResult() bool   // 判断当前 turn 是否已经有 tool result
func (l *Loop) runStreaming(ctx, schemas)  // 排空 chunk channel 并组装 content + tool_calls
```

`Run()` 内 dispatch 逻辑：
```go
useStream := l.streaming && !l.hasPriorToolResult()
if useStream {
    toolCalls, content, err = l.runStreaming(ctx, schemas)
} else {
    toolCalls, content, err = l.adapter.NonStreaming(ctx, ...)
}
```

**配置接入**：
- `internal/config/config.go` 新增 `LLMConfig { Streaming bool }`，对应 `llm.streaming:` YAML 键
- `config.yaml` 增加 `llm:` 配置示例（默认注释掉 = off）
- `cmd/qcli/main.go` 调用 `loop.SetStreaming(cfg.LLM.Streaming)` 并打印 INFO 行

**Adapter 层修复**（在 v0.6 早期已经做完）：
- `internal/llm/openai.go` `Stream` 方法：用 `bufio.Reader.ReadString` 替代 `bufio.Scanner`，每次 `readLine()` 前 select ctx.Done()，让 ESC 可以在行间生效；tool_calls 累积到 `[DONE]` 才 flush，避免分片竞态
- `internal/llm/mock.go` `Stream` 方法：tool_call chunk 改用 `defer` 在文本之后发送，匹配真实 OpenAI 顺序

**测试**：在 4.0.3 的 22 用例基础上新增 5 用例（共 27）：
- `TestOpenAI_Stream_TextEmittedIncrementally` —— 文本实时逐 chunk 发出
- `TestOpenAI_Stream_ToolCallArgumentsAccumulated` —— 多片 arguments 完整拼装
- `TestOpenAI_Stream_CancelMidStream` —— ctx cancel 后流立即关闭
- `TestMock_Stream_TextBeforeToolCall` —— mock 顺序匹配真实 OpenAI
- `TestLoop_Run_StreamingFirstCall_ThenNonStreaming` —— **首次走 Stream、续接走 NonStreaming**
- `TestLoop_Run_StreamingDisabled_FallsBackToNonStreaming` —— 关掉时纯 NonStreaming
- `TestLoop_Run_StreamingAfterPriorToolResult_UsesNonStreaming` —— history 里有 tool result 时强制 NonStreaming

**Smoke test 验证**（mock provider，`llm.streaming: true`，用户输入 `use a tool please`）：
```
[DEBUG] [AGENT] first call: using SSE Stream (Plan C)
[DEBUG] [AGENT] tool_calls received: 1
[DEBUG] [AGENT] calling NonStreaming with tool result...
```
首次 SSE → 工具执行 → 续接 NonStreaming，行为符合预期。

---

### 4.0.5 v0.7：非交互式 `-chat` 模式（本次）

**目标**：补一个能"快速测一下"的方式。`./qcli -chat "<msg>"` 单次 turn 跑完退出、输出到 stdout、可走流式。脚本化与冒烟测试利器，不开 TUI 也不依赖 stdin 行为。

**实现**：

1. **`agent.Loop.RunOnce(ctx, userMessage, hooks) (string, error)`** —— `Hooks{OnTextChunk, OnToolCall}` 回调式驱动，TUI 路径不受影响。底层复用 `runStreamingWithHooks`（注意：此路径**不再**调 `logger.StreamWrite`，避免与 hook 双重打印到 stdout）。
2. **`Loop.IsStreaming() bool`** getter，让 main 能感知当前流式状态。
3. **`main.go` 新增 `-chat "<msg>"` 和 `-streaming` 标志位**：
   - `-chat`：值就是要发的消息；非空时跳过 TUI 走 `runChatMode`
   - `-streaming`：在 `-chat` 模式下强制开启 Plan C（覆盖 `cfg.LLM.Streaming`）
   - `runChatMode` 用 `bufio.NewWriterSize(os.Stdout, 4096)` + 每 chunk `Flush()`，保证管道/重定向场景下也能"实时"看到输出
4. **5 个 agent 包新测试**（`TestLoop_RunOnce_*`）：simple text、tool execution、streaming 多次 chunk、nil hook 安全、max turns 上限。

**Smoke 验证**（mock LLM）：

```bash
# 简单文本
$ ./qcli.exe -provider mock -chat "hi"
[#1] This is a mock response from mock-llm. How can I help you?

# 工具调用 —— 文本流 → [tool: ...] → 续接文本
$ ./qcli.exe -provider mock -chat "please use a tool"
[#1] Sure, I will execute the shell command for you.
[tool: shell]
[args: {"command":"echo hello"}]
[result: hello ]
The shell command has been executed. Here is the result:
This is a mock response from mock-llm. How can I help you?

# 强制流式
$ ./qcli.exe -provider mock -chat "hi" -streaming
[INFO ] streaming mode: forced on by -streaming flag
[#1] This is a mock response from mock-llm. How can I help you?

# 无 config 时（默认 NonStreaming）一次性输出
$ ./qcli.exe -provider mock -chat "hi" -config /dev/null
This is a mock response from mock-llm. How can I help you?
```

**关键设计取舍**：
- **不**接受 `-chat` 不带 value（避免 Go flag 库对 String flag 的强 value 约束带来的 `-chat -debug` 解析歧义）。用户写 `-chat "<msg>"` 是规范用法。
- **不**支持 stdin/positional 回退：和 flag 库打架 + 多数用例 pipe 时本来就会用 `-chat -` 之类的替代方案。YAGNI。
- **不**调 `logger.StreamWrite`：因为 hook 已经是 stdout 的 sink，logger 写会双倍打印。TUI 路径继续走 `runStreaming` → `StreamWrite`，互不干扰。

### 4.1 MiniMax 多轮 tool_call 500 错误（已解决）

**根因**：`internal/llm/types.go` 的 `ToolCall` 结构使用了**扁平** JSON tag：

```go
// 之前（错）
type ToolCall struct {
    ID    string `json:"id"`
    Name  string `json:"name"`        // ← 实际序列化到顶层
    Input string `json:"arguments"`   // ← 实际序列化到顶层
}
```

第一轮请求时 `tools` schema 用了嵌套结构（正确），但 assistant 消息里回放的 `tool_calls` 数组是扁平的：

```json
{ "id": "call_xxx", "name": "shell", "arguments": "..." }
```

MiniMax 在第二轮校验 assistant 消息时找不到 `tool_calls[].function.arguments` 字段，直接返回 `unknown error (1000)` / `2013 invalid function arguments json string`。

**修复**：把 `ToolCall` 改成嵌套结构，匹配 OpenAI 协议：

```go
// 之后（对）
type ToolCall struct {
    ID       string `json:"id"`
    Type     string `json:"type,omitempty"`
    Function struct {
        Name      string `json:"name"`
        Arguments string `json:"arguments"`
    } `json:"function"`
}
```

**诊断过程**：
1. 写 `cmd/dump-req/main.go` —— 绕过 TUI，构造硬编码 messages 序列直接打 MiniMax
2. 跑两轮 user→tool_call→tool_result，发现第二轮 500
3. 改 dump-req 把 assistant 消息的 tool_calls 改成嵌套结构，**第二轮直接 status=200**
4. 锁定根因，回到 openai.go/types.go 改代码
5. 端到端跑真实 qcli.exe，连跑 4 轮 tool_call 全成功

**修改的文件**：
- `internal/llm/types.go` — 改 ToolCall 为嵌套结构，加 ToolName/Arguments/SetArguments 便利方法
- `internal/llm/openai.go` — NonStreaming 和 Stream 解析时写入 Function 字段
- `internal/llm/mock.go` — Mock 也用新结构
- `internal/agent/loop.go` — 改用 `tc.ToolName()` / `tc.Arguments()`
- `cmd/dump-req/main.go` — 诊断脚本

---

## 5. 仍可优化（非阻塞）

### 5.1 `buildMessages` 第二轮不 prepend system prompt
当前 `agent/loop.go:188-201` 在 history 长度 ≥ 2 时直接 `return l.history`，不再加 system prompt。**端到端测试发现不影响 MiniMax 工作**（多轮 tool_call 全部 200），但 OpenAI 官方 spec 推荐始终带 system prompt。可后续优化。

### 5.2 Tool result 字符串清洗
`loop.go:152-161` 把 result 截断到 300 字符 + 去换行 + 去非 ASCII。这是针对 MiniMax 的特殊处理，OpenAI 官方没有这种限制。如果未来切到其他 provider，可以放宽。

### 5.3 shell skill `mkdir tmp` 在 PowerShell 上 exit 1
PowerShell 的 `mkdir tmp` 当目录已存在时返回 exit code 1，模型多次重试后改为用 file skill 兜底。可考虑在 shell skill 里把 `exit code 1` 的 "directory exists" 类错误转成 success，但优先级低。

---

## 6. 当前关键代码状态

### 5.1 LLM Adapter 接口（`internal/llm/adapter.go`）

```go
type Adapter interface {
    Stream(ctx context.Context, messages []Message, tools []ToolDefinition) (<-chan Chunk, context.CancelFunc, error)
    NonStreaming(ctx context.Context, messages []Message, tools []ToolDefinition) ([]ToolCall, string, error)
    Name() string
}
```

### 5.2 OpenAI Adapter NonStreaming（`internal/llm/openai.go`）

```go
func (a *OpenAIAdapter) NonStreaming(ctx context.Context, messages []Message, tools []ToolDefinition) ([]ToolCall, string, error) {
    reqBody := map[string]any{
        "model":    a.model,
        "messages": messages,
        // 注意：没有显式设置 "stream": false
    }
    if len(tools) > 0 { reqBody["tools"] = reqTools }
    // ... POST 到 baseURL + "/chat/completions"
    // 解析 choices[0].message.content 和 choices[0].message.tool_calls
}
```

### 5.3 Agent Loop（`internal/agent/loop.go`）

```go
func (l *Loop) Run(ctx context.Context, userInput string) (string, []Turn, error) {
    l.AddMessage("user", userInput)
    schemas := skill.GetSchemas()

    toolCalls, content, err := l.adapter.NonStreaming(ctx, l.buildMessages(), schemas)
    if content != "" { l.logger.StreamWrite(content) }

    for len(toolCalls) > 0 {
        tc := toolCalls[0]  // 每次只处理一个
        result, _ := s.Execute(ctx, tc.Input)
        // 清理：truncate 300chars, 去除 \r\n, 去除非 ASCII

        l.AddAssistantMessageWithToolCalls(content, []llm.ToolCall{tc})
        l.AddToolResult(tc.ID, result)

        newToolCalls, newContent, err := l.adapter.NonStreaming(ctx, l.buildMessages(), schemas)
        toolCalls = newToolCalls
        content = newContent
    }
    return content, turns, nil
}
```

### 5.4 Message 类型（`internal/llm/types.go`）

```go
type Message struct {
    Role       string     `json:"role"`
    Content    string     `json:"content"`
    ToolCallID string     `json:"tool_call_id,omitempty"`
    ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type ToolCall struct {
    ID    string `json:"id"`
    Name  string `json:"name"`
    Input string `json:"arguments"`
}
```

### 5.5 shell skill（`internal/skill/shell/shell.go`）

已简化：
- 删除 `translateCommand`（Unix→PowerShell 翻译）
- 删除 `containsSensitive`、`ParseInput`、`Description()`
- 合并输入解析为 `parseInput`
- ToolSchema description 简化为 "Use the {shell} syntax appropriate for the current OS"

---

## 6. 端到端验证

**Case**：用户说"在当前目录的创建tmp目录"

**流程**（来自 app.log 真实运行）：

| 轮 | 请求 | 响应 | 状态 |
|---|------|------|------|
| 1 | user message | tool_call(shell mkdir tmp) | 200 |
| 2 | + assistant(tool_calls) + tool(error exit 1) | tool_call(shell ls -la) | 200 |
| 3 | + assistant + tool(error) | tool_call(shell pwd && mkdir tmp && ls -la) | 200 |
| 4 | + assistant + tool(error) | tool_call(file write tmp/.gitkeep) | 200 |
| 5 | + assistant + tool(success) | text "已成功创建..." finish=stop | 200 |

**结论**：4 轮 tool_call 全部 200，最终正常返回文本。修复有效。

---

## 7. 下一步计划

### 7.1 立即要做的诊断

1. **抓取真实请求体**：在 `NonStreaming` 发送前把完整 JSON 写到日志（不只是截断 800 字节）
2. **抓取真实响应体**：在解析前把 500 错误响应的 body 完整写到日志
3. **对比 OpenAI 官方 spec**：检查 message 字段顺序、`tool_call_id` 字段名大小写等
4. **测试单次请求**：先验证不带 tool_call 的普通对话能跑通
5. **测试一次 tool_call**：发 user message → tool_call → tool result → 期望正常响应

> ✅ 第 1、2、3、5 项已完成（`cmd/dump-req/main.go` 验证），根因是 `ToolCall` JSON tag 用了扁平结构。

### 7.2 重构方向（可选）

如果 MiniMax 兼容性问题太复杂，考虑：
- **切换到 anthropic 协议**：Anthropic 的 tool use 协议可能更清晰
- **降低 tool_call 复杂度**：先用 mock provider + Anthropic SDK 跑通流程，再回头处理 OpenAI 兼容性问题
- **加详细 trace 模式**：在 TUI 之外加一个 `--trace` 标志，把每个请求/响应 dump 到单独文件

### 6.3 最小验证脚本

写一个 `cmd/test-tool-call/main.go`：
1. 不走 TUI，构造 messages 直接调 OpenAI adapter
2. 手动跑两轮：user → tool_call → tool result
3. 把每轮的请求/响应完整 dump 到 stdout
4. 找出 MiniMax 真正报错的位置

---

## 7. 当前构建状态

```bash
$ cd qcli
$ go build ./...
# 编译通过
```

可执行文件位置：`qcli/qcli.exe`（或 `qcli/qcli`，取决于 OS）

---

## 8. 关键文件位置

| 文件 | 路径 |
|------|------|
| 入口 | `qcli/cmd/qcli/main.go` |
| Agent Loop | `qcli/internal/agent/loop.go` |
| OpenAI Adapter | `qcli/internal/llm/openai.go` |
| 类型定义 | `qcli/internal/llm/types.go` |
| 接口 | `qcli/internal/llm/adapter.go` |
| Mock | `qcli/internal/llm/mock.go` |
| Shell Skill | `qcli/internal/skill/shell/shell.go` |
| File Skill | `qcli/internal/skill/file/file.go` |
| 配置 | `qcli/internal/config/config.go` |
| 日志 | `qcli/internal/logging/logger.go` |
| TUI | `qcli/internal/ui/tui.go` |
| 配置文件 | `qcli/config.yaml` |

---

## 9. 调试技巧

### 9.1 启用 DEBUG 日志

```yaml
# config.yaml
debug: true
log_file: app.log
log_append: false  # 每次启动覆盖旧日志
```

### 9.2 用 Mock provider 跑

```yaml
# config.yaml
provider: mock
```

### 9.3 直接看请求/响应

`internal/llm/openai.go` 的 `NonStreaming` 已经有 debug 日志：
```go
a.logger.Debug("OPENAI", fmt.Sprintf("request body: %s", bodyBytes))
a.logger.Debug("OPENAI", fmt.Sprintf("NonStreaming response body: %s", string(fullBody)))
```

如果输出截断（800 / 500 字节），直接修改这里的截断长度。

---

## 10. 下次开工直接看这里

1. 打开 `qcli/internal/llm/openai.go` 的 `NonStreaming` 方法
2. 把请求/响应日志的截断长度调到 0（输出完整内容）
3. 跑一个带 tool_call 的 case，看完整 500 响应
4. 对比 OpenAI 官方 function calling spec（https://platform.openai.com/docs/guides/function-calling）
5. 从请求体的 message 数组结构开始查

---

*本文件由 AI 助手在项目暂停时自动生成，用于下次开工快速恢复上下文。*
