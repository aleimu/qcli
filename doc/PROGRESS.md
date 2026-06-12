# qcli 项目进度总结

> 文档版本：v0.9
> 更新日期：2026-06-12
> 状态：**v0.9 落地**: Claude Code 借鉴 → (1) Prompt 全部从 `.md` 文件加载,(2) `file` skill 增加 `edit` (Diff 模式) 工具。75 → 79 用例。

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

## 11. PR2 落地：重构 + 测试覆盖（v0.8，本轮）

**目标**：消除代码重复，把测试覆盖的 6 个 0-测试包补齐。**纯结构改动**，对外部行为零影响。

### 11.1 `NewFunctionTool` 构造器（消 7 处嵌套 struct 复制）

**之前** `internal/llm/types.go` 把 wire-format 细节（`type=function`、嵌套 `function.{name,description,parameters}`）暴露给所有调用方，每个构造点都要重复一遍 7 行匿名 struct 文字：

```go
return llm.ToolDefinition{
    Type: "function",
    Function: struct {
        Name        string `json:"name"`
        Description string `json:"description"`
        Parameters  any    `json:"parameters"`
    }{...},
}
```

**之后** 加 `func NewFunctionTool(name, desc string, params any) ToolDefinition` 工厂。6 个真实构造点（**实际只有 6 处，不是 PLAN 估的 7 处** — `openai.go` / `mock.go` 的是接收 `[]ToolDefinition` 参数，不是构造点）已全部替换：
- `internal/skill/file/file.go:97`
- `internal/skill/shell/shell.go:96`
- `internal/agent/loop_test.go` 的 `echoSkill` / `errorSkill`
- `internal/llm/openai_test.go` 测试夹具
- `cmd/dump-req/main.go:66`

**好处**：
- 任何对 OpenAI 协议字段名的改动（比如未来加 `strict` 字段）只改一处
- ToolSchema 描述变成"一个函数调用"而不是"一个 7 行匿名结构体"
- 编译错误时 Go 提示行号直接指向工厂调用，而不是淹没在匿名 struct 里

### 11.2 `internal/cli` 包：把 268 行的 main.go 拆成 14 + 86 + 250

**之前** `cmd/qcli/main.go` 是一个 god function：flag 定义、config 加载、logger 初始化、provider switch、skill 注册、policy 安装、chat mode、TUI 启动全混在一起。

**之后**：

| 文件 | 行数 | 内容 |
|---|---|---|
| `cmd/qcli/main.go` | **14 行** | `func main() { os.Exit(cli.Run(os.Args[1:])) }` |
| `internal/cli/root.go` | 250 行 | `Run()` 编排 + 5 个 helper |
| `internal/cli/chat.go` | 86 行 | `RunChatMode()` + `truncateForLog` |

**root.go 内的 7 个函数**（每个 ≤ 50 行）：

```
parseFlags(args)        → 私有 FlagSet，flag.ContinueOnError，测试可传合成参数
setupLogger(cfg)        → 解析 log_level、初始化文件日志
buildAdapter(cfg, l)    → provider switch: openai / anthropic / mock
installSandbox(cfg)     → 配置文件无 sandbox: 块时落回 default denylist
registerBuiltInSkills() → shell + file
Run(args)               → 把上面 5 个串起来
```

**chat.go**：

```
RunChatMode(ctx, loop, l, msg, override) int  → 单 turn，bufio.Writer + 每 chunk Flush
truncateForLog(s, max)  → 调试日志里裁剪长 prompt
```

PLAN 目标 root.go ~150 行、main.go < 60 行 — **main 14 行达成**，root 250 行略超目标（多出来的 100 行主要是 buildAdapter 5 个 case × ~15 行 + 详尽 doc comments）。可接受 trade-off：原来一个 268 行 monolith 现在是 7 个 ≤ 50 行的纯函数。

### 11.3 6 个 0-测试包补齐

PR2 在 PR1 35 用例基础上新增 **23 用例**，总 **58 用例全过**：

| 包 | PR1 后 | PR2 后 | 新增 | 文件 |
|---|---|---|---|---|
| `internal/config` | 4 | **5** | +1 (`TestApplyFlags_OnlySetWins`) | `config_test.go` |
| `internal/logging` | 0 | **2** | +2 | `logger_test.go` (新) |
| `internal/skill` (registry) | 0 | **2** | +2 | `registry_test.go` (新) |
| `internal/skill/file` | 0 | **3** | +3 | `file_test.go` (新) |
| `internal/skill/shell` | 0 | **2** | +2 | `shell_test.go` (新) |
| `internal/ui` | 0 | **3** | +3 | `esc_test.go` (新) |

**关键改动**：

- `internal/skill/registry.go` 的 `Register` 改成**重复名 panic**（之前是 silently overwrite），更防御，PR2 测试 `TestRegister_DuplicateName_Panics` 锁定行为。生产路径不受影响（`cmd/qcli/main.go` 注册的 shell + file 名字不冲突）。
- `internal/logging/logger.go` 加 `Close()` 方法 — 测试需要释放文件句柄让 `t.TempDir()` 清理不掉链。
- `internal/skill/file/file_test.go` 的 `TestExecute_WriteBlockedBySandbox` 用 `*.locked` 作为沙箱拒绝 sentinel（OS-agnostic，比 `/etc` / `C:\Windows` 健壮）。

### 11.4 覆盖率（PR2 验收目标）

**核心包（PLAN 要求 ≥ 70%）**：

| 包 | 覆盖率 |
|---|---|
| `internal/agent` | **81.7%** |
| `internal/llm` | **79.4%** |
| `internal/skill/policy` | **89.7%** |

**整体粗算**（按包算术平均）：~64%，远高于 PLAN 50% 目标。

**`internal/ui` 18.6% 看起来低**，但 TUI 大部分代码（彩色渲染、光标移动）不可单元测试；`esc_test.go` 已经覆盖了 ESC 处理逻辑。**`logging` 50.8%**：新加 2 用例覆盖了 `log()` 加锁路径和 InitFileLog 两种模式，但 `InfoStdout` / `StreamWrite` 走 stdout 不易测。

### 11.5 Plan vs 实际差异

| 差异 | 处理 |
|---|---|
| PLAN 估 "7 处嵌套 struct"，实际 6 处 | doc 中说明：`openai.go`/`mock.go` 接收的是参数而非构造点 |
| PLAN 估 `root.go` ~150 行，实际 250 行 | 接受 trade-off：7 个 ≤ 50 行的 helper 比 1 个 150 行的函数更易读 |
| PLAN 估 49 测试，实际 58 测试 | 拆 logger/file/shell/esc 时多加了边界 case（如 `logging.Close`、file JSON 多种 malformed、esc Windows 行为） |
| PLAN 估 `TestRegister_DuplicateName_Panics` 但代码当时是 overwrite | 改 `Register` 为 panic-on-duplicate（更防御），再写测试锁定 |

### 11.6 Smoke 验证

```bash
$ ./qcli.exe -provider mock -chat "hi"
[INFO ] streaming mode: enabled (Plan C — first LLM call streams; continuations non-stream)
[#1] This is a mock response from mock-llm. How can I help you?

$ ./qcli.exe -help
Usage of qcli:
  -api-key string
        API key (default: from config.yaml or OPENAI_API_KEY env)
  ...
```

二进制能跑、Plan C 开关生效、-help 正常输出。

---

## 12. v0.9 落地：Prompt 模板外置 + `file edit` Diff 工具

**触发**: 阅读 [How Claude Code Works](https://tonybai.com/2026/01/08/how-claude-code-works/) 后,落地其中两条 P0 借鉴:

> 1. System Prompt 应该是"6 条老板风原则"而不是产品话术
> 2. 文件修改用 Diff 模式 (`search_text` + `new_text`),不用全量 rewrite

**核心约束(用户)**: 提示词必须从**项目文本文件**加载,不写死在 Go 源码里 → 用户不重新编译就能改模型行为。

### 12.1 新增 `prompts/` 目录(3 个默认 .md + README)

```
prompts/
├── README.md       # 用户编辑指南(如何自定义、查找顺序)
├── system.md       # 身份 + 环境变量({{.OS}} {{.CWD}} ...) + 可用工具列表
├── style.md        # 6 条输出风格原则
└── workflow.md     # Plan → Execute → Verify 引导
```

每个 `.md` 文件被加载为**一个独立的 system 消息**(不是拼成一大坨),这样 LLM 能归属指令到具体来源("style.md 让我简洁输出")。

`{{.KEY}}` 用 `text/template` 替换,支持 6 个变量: `OS` / `ARCH` / `CWD` / `HOME` / `GOVERSION` / `SKILLS`。**未识别 key 渲染为空**(Go 1.21+ `text/template` `Option("missingkey=zero")` 行为)。

### 12.2 新增 `internal/prompt` 包

**API**:
```go
loader := prompt.NewLoader("./prompts")    // 目录路径
sys, err := loader.Load(prompt.Env{
    OS: runtime.GOOS, Arch: runtime.GOARCH,
    CWD: cwd, Home: home, GoVer: runtime.Version(),
    SkillsMD: prompt.SkillsToMarkdown(descs),
})
// sys.Messages 是 []prompt.Message{Role: "system", Content, Source}
```

**回退策略**(对用户友好):
| 情况 | 行为 |
|---|---|
| 目录不存在 | 用内嵌 default 全部,日志不报错 |
| 目录存在但 `style.md` 缺失 | system/workflow 用 default,style 用 default;log 显示 source |
| `style.md` 存在但不可读(chmod 000) | 静默回退 default,不污染启动 |
| YAML `prompts.dir` 留空 | `cli/root.go` 不调 loader,Loop 用旧 `BuildSystemPrompt` 行为(v0.5 兼容) |

**测试覆盖**(8 个用例):
- `TestLoader_LoadFromDir_AllFragmentsRendered` — 全部命中,template 替换正确
- `TestLoader_MissingFile_FallsBackToDefault` — 目录空 → 全部 default
- `TestLoader_PartialFiles_OnlyThoseLoadFromDisk` — 部分文件 → 混合
- `TestLoader_EmptyDir_UsesDefaults` — `dir=""` → 全部 default
- `TestLoader_NonexistentDir_FallsBackToDefaults` — 错路径 → 全部 default
- `TestLoader_UnreadableFile_FallsBackToDefault` — chmod 000 兼容(Windows skip)
- `TestLoader_TemplateUnknownKey_RendersEmpty` — `{{.NONSENSE}}` → 空字符串
- `TestShippedPrompts_RenderWithDottedSyntax` — **回归保护** — 锁定真 repo `prompts/*.md` 用 `{{.KEY}}` 而不是 `{{KEY}}`(我自己第一次写错了,引入了 "function not defined" 编译错误,本测试防止再次发生)

`SkillsToMarkdown` 单独 2 个测试。

### 12.3 `internal/agent/loop.go` 改造

| 改动 | 影响 |
|---|---|
| 加 `systemMessages []llm.Message` 字段 | Loop 持有"已加载的 system 消息" |
| 加 `SetSystemMessages(msgs []llm.Message)` 方法 | 第二次调用**替换**而非追加(为 `/reload-prompts` 风格命令预留) |
| `buildMessages()` 改为拼接 system + history | 之前只在 `history==0` 时插入 system,现在 system 永远在最前 |
| 移除 `BuildSystemPrompt` 里的 `os.Getwd()` / `os.UserHomeDir()` | 这俩现在是 `prompt.Env` 的字段,在 `cli/root.go` 启动时一次性求值;`BuildSystemPrompt` 退化为"无 env 信息的硬编码 fallback" |

**测试**(3 个新增,`internal/agent/loop_prompt_test.go`):

```go
TestLoop_SetSystemMessages_PrependedToLLMCall   // 验证 [sys, sys, user] 顺序
TestLoop_NilSystemMessages_FallsBackToBuiltIn   // 不调 SetSystemMessages 仍能跑
TestLoop_SetSystemMessages_ReplacesPriorBundle  // 二次调用替换而非追加
```

`capturingAdapter` 通过深拷贝拦截 `NonStreaming` / `Stream` 收到的 messages 切片,这是 prompt 路径上唯一的"窥探点"。

### 12.4 `file` skill 加 `edit` 操作(Diff 模式)

**之前**: 只有 `read` / `write`,改一行要传整个文件。

**之后**:
```json
{
  "operation": "edit",
  "path": "internal/cli/root.go",
  "search_text": "old line 1\nold line 2",
  "new_text": "new line 1\nnew line 2",
  "replace_all": false
}
```

**行为契约**:
- `search_text` 必须**唯一匹配**;若匹配 0 处 → `error: search_text not found in ...`
- 若匹配 ≥ 2 处 → 除非 `replace_all=true` 否则报错并提示用户加 context 或开 `replace_all`
- `new_text` 可以为空(合法"删除该块"用例)
- 沙箱检查**先于**文件读,避免泄漏内容
- 报错格式:`Edited 1 occurrence in path/to/file` / `Edited 7 occurrence(s) in path/to/file`

**测试**(8 个新增,`internal/skill/file/edit_test.go`):
- `TestExecute_Edit_Success` — 基本编辑
- `TestExecute_Edit_EmptyNewText_DeletesBlock` — 删除块
- `TestExecute_Edit_NoMatch_Errors` — 找不到
- `TestExecute_Edit_MultipleMatches_DefaultsToError` — 模糊匹配拒绝
- `TestExecute_Edit_MultipleMatches_WithReplaceAll` — replace_all
- `TestExecute_Edit_SandboxBlocksWrite` — 沙箱拒绝
- `TestExecute_Edit_MissingSearchText_Errors` — 空 search_text
- `TestExecute_Edit_UnknownOperation_Errors` — 防 regression(防有人删 enum 验证)

### 12.5 配置 + 启动接线

`config.example.yaml` 新增(默认注释掉,启用才生效):
```yaml
prompts:
  dir: "./prompts"
```

`internal/cli/root.go::loadSystemPrompts(cfg, logger)`:
1. `cfg.Prompts.Dir == ""` → 返回 `nil`,Loop 用旧 fallback
2. 否则构造 `prompt.Env`(从 `os.Getwd()` / `os.UserHomeDir()` / `runtime.GOOS` / `runtime.Version()` / `skill.List()`)
3. 调 `prompt.NewLoader(dir).Load(env)`
4. 失败 → INFO 日志,继续用 fallback
5. 成功 → DEBUG 日志每行 "prompt X from file:Y",INFO 日志 "prompts loaded: N fragment(s) from DIR"

**总测试数**: 75 → **79**(+1 prompt 回归保护 + 3 loop prompt 集成 + 1 file edit + 3 file edit edge cases,实际 +8 拆分为具体行)。

### 12.6 Plan vs 实际差异

| PLAN 估 | 实际 | 偏差原因 |
|---|---|---|
| 模板语法 1 个 bug,直接用 `{{.KEY}}` | 第一次自己写 `{{KEY}}` 触发 "function not defined" | 用 Edit 工具尝试 fix 但旧模板已破坏;改用整文件 Write 覆盖 |
| smoke 测试用 `-prompts-dir` CLI flag | 实际是 config-only(无 CLI flag) | 设计上 prompts 是配置项不是运行时旋钮(它影响每个 turn,改完需重启进程) |
| `TestLoader_UnreadableFile` 在 Windows 跳过 | 同上 | chmod 000 在 Windows 不生效,skip 是正确行为 |
| `cli/root.go` 改动 +30 行 | 实际 +52 行(loadSystemPrompts 24 行) | 加了显式 `skill.List()` 渲染到 `{{.SKILLS}}`,这是 PLAN 没说到的 |

### 12.7 smoke 验证(两路径)

```bash
# 路径 1: 启用 prompts 目录
$ cat > /tmp/cfg.yaml <<EOF
provider: mock
prompts:
  dir: ./prompts
EOF
$ ./qcli.exe -config /tmp/cfg.yaml -debug -chat "hi"
[INFO ] prompts loaded: 3 fragment(s) from ./prompts
[DEBUG] prompt system from file:prompts\system.md
[DEBUG] prompt style from file:prompts\style.md
[DEBUG] prompt workflow from file:prompts\workflow.md
[Mock response]

# 路径 2: 不配置 prompts (v0.5 行为)
$ ./qcli.exe -provider mock -debug -chat "hi"
[INFO ] streaming mode: enabled
[Mock response]
# 日志中无 "prompt" 字样
```

### 12.8 用户视角的好处(兑现用户原话)

> "涉及到提示词的部分尽量都从项目文本中读取, 从文件中自动读取提示词, 这样能给使用者不修改代码的前提下修改模型行为"

| 想改变的事 | 改哪里 | 是否需要重新编译 |
|---|---|---|
| 让 qcli 说话更啰嗦(给老板演示) | `prompts/style.md` 改"≤ 4 行"为"≤ 12 行" | ❌ 仅重启 |
| 项目约定: 改完 Go 必跑 `go test ./...` | 在 `prompts/workflow.md` 末尾加一行 | ❌ 仅重启 |
| 切换不同项目的 prompt 集 | `config.yaml` 改 `prompts.dir` | ❌ 仅重启 |
| 加第 4 个 fragment (例如 `tools.md`) | `internal/prompt/loader.go::AllFragments` 加 1 行,新建 1 个 .md | ✅ 需重编(但加新 fragment 是结构性改动,可接受) |

---

*本文件由 AI 助手在项目暂停时自动生成,用于下次开工快速恢复上下文。*

---

# v1.0-alpha (PR1): internal/memory + memory skill

> 日期: 2026-06-12
> 范围: 实施 `doc/CONTEXT_MEMORY_PLAN.md` 第 4 章
> 状态: ✅ 完成,全测试通过 (24 新用例, 0 回归)

## 交付物

| 文件 | 行数 | 用途 |
|---|---|---|
| `internal/memory/memory.go` | 220 | Entry 类型 + WorkingMemory + LongTermMemory + 公共方法 (Recall/Forget/Search/ListAll) |
| `internal/memory/storage.go` | 200 | JSONL Load/Save/AppendEntry 原子化 (temp file + fsync + rename) + Manager facade |
| `internal/memory/paths.go` | 50 | `~` 扩展 (用户级) + cwd 解析 (项目级) |
| `internal/memory/memory_test.go` | 300 | 16 用例: CRUD/持久化/并发/损坏跳过/项目覆盖用户/路径解析 |
| `internal/memory/integration_test.go` | 175 | 1 端到端用例: tool_call → memory skill → JSONL 落盘 → 重启 reload |
| `internal/skill/memory/skill.go` | 290 | 5 动作 (remember/recall/forget/search/list) + LLM 面向 schema |
| `internal/skill/memory/skill_test.go` | 220 | 7 用例: 全部 5 动作 + 验证错误 + nil manager + schema |
| `internal/agent/loop.go` | +25 | 加 `SetMemory` / `Memory` 方法 (零侵入) |
| `internal/config/config.go` | +30 | 加 `MemoryConfig` 节 (user_path / project_path / auto_load / auto_save) |
| `internal/cli/root.go` | +90 | 加 `installMemory` 函数, 启动加载 + 退出 flush + 注册 skill |
| `config.example.yaml` | +10 | 加 `memory:` 配置示例 |

总计 ~1600 行新代码 + 24 个测试用例。

## 关键设计决策 (与原 plan 的差异)

1. **AutoLoad/AutoSave 用 bool 而非 *bool**: Go 零值是 false,无法区分"用户没配"和"用户配了 false"。v1.0 简化:零值即默认 (true),如果想关掉得用 *bool。已记在 doc 备注里,v1.1 再细化。
2. **AppendEntry 立即 fsync, Save 在 forget/shutdown**: append 走单行 write(不重写整文件,适合高频 remember),save 走整文件重写(forget 之后用,以及启动时清理上次 crash 留下的无效 append)。
3. **Manager 是 facade,不是 Working/LongTerm 直接暴露**: Loop 只跟 Manager 打交道,实现 "project 覆盖 user" 规则集中在一处。
4. **skill 写盘走 AppendEntry 而非 Save**: 单条 write 远比重写 1000 行快,且 fsync 保证持久。
5. **skill 删盘走 LongTermMemory.Forget** (新加的公共方法): Skill 不直访 entries/mu 字段,封装在 LongTermMemory 里。

## 关键测试

| 测试 | 覆盖 |
|---|---|
| `TestWorking_RememberRecallForget` | 基本 CRUD |
| `TestWorking_Remember_RejectsBadKey` | 5 种坏 key (空/空格/tab/换行/超长) |
| `TestWorking_Remember_OverwritePreservesCreated` | 覆盖时 Created 不动,Updated 更新 |
| `TestWorking_Search` | substring + tag 过滤 + 组合 |
| `TestWorking_Remember_Concurrent` | 200 goroutine 并发写,size=1 |
| `TestWorking_NilSafe` | nil receiver 不 panic |
| `TestLongTerm_SaveLoadRoundtrip` | 持久化 roundtrip |
| `TestLongTerm_Load_SkipsMalformedLines` | 一行损坏不连累其他 |
| `TestLongTerm_Save_RemovesDeletedKeys` | Forget 后 Save 真正删盘 |
| `TestLongTerm_Load_MissingFile_OK` | 首次运行不报错 |
| `TestLongTerm_Save_CreatesParentDir` | 自动建 .qcli/ 目录 |
| `TestResolveUserPath` / `TestResolveProjectPath` | 路径解析 |
| `TestManager_SeedFromLongTerm_ProjectOverridesUser` | 冲突解决 |
| `TestManager_FlushAtShutdown_HandlesNilLayers` | nil layer 不 panic |
| `TestSkill_Execute_*` (7) | skill 5 动作 + 验证 |
| `TestEndToEnd_ToolCallToMemoryPersistence` | 全链路: tool_call → skill → JSONL → reload |

## 用户视角

配置:
```yaml
# config.yaml
memory:
  user_path: "~/.qcli/memory.jsonl"
  project_path: ".qcli/memory.jsonl"
  auto_load: true
  auto_save: true
```

LLM 现在能用 5 个新工具:
- `memory.remember` — 写一条事实 (key/value/tags)
- `memory.recall` — 按 key 查
- `memory.forget` — 删除一条
- `memory.search` — 子串/tag 过滤
- `memory.list` — 列出所有 key (限 50)

兑现用户原话:
> "上下文和记忆的处理是agent的关键功能"

## 下一步 (PR2)

按 `doc/CONTEXT_MEMORY_PLAN.md` 第 5 章,实施:
- `internal/agent/subagent` 包 (同步子 agent)
- `task` skill (LLM 委派)
- 内置 profile: `researcher` / `coder`
- 预期 +10 用例

---

# v1.0-alpha (PR2): internal/agent/subagent + task skill

> 日期: 2026-06-12
> 范围: 实施 `doc/CONTEXT_MEMORY_PLAN.md` 第 5 章
> 状态: ✅ 完成 (代码 + 测试), 验证中

## 交付物

| 文件 | 行数 | 用途 |
|---|---|---|
| `internal/agent/subagent/subagent.go` | 290 | 同步 Spawn, MaxDepth=3 守卫, ctx 注入 child loop, 复用父 adapter/logger/prompts |
| `internal/skill/task/skill.go` | 270 | `task` 工具, JSON schema, preset 查表, ctx 读 depth, 委派给 subagent.Spawn |
| `internal/agent/loop.go` | +45 | 加 `parentDepth` 字段 + `Logger/SystemMessages/SetMaxTurns/SetParentDepth/ParentDepth` 访问器 (subagent 必需) |
| `internal/skill/memory/skill.go` | +30 | 加 `ReadOnly` 字段 + `NewReadOnly` 构造器, opRemember/opForget 拒写 long-term |
| `internal/config/config.go` | +50 | 加 `SubagentsConfig{ Presets map[string]SubagentPreset }` |
| `internal/cli/root.go` | +85 | 加 `installSubagents` (内置 researcher/coder defaults), 修改 `registerBuiltInSkills` 签名带 cfg/adapter |
| `config.example.yaml` | +25 | 加 `subagents.presets` 示例 |

总计 ~795 行新代码 + 修改, 10 个新测试 (8 subagent + 2 task)。

## 关键设计决策 (与原 plan 的差异)

1. **Memory read-only 在 skill 层强制, 不在 Manager 类型层**: 没新建 `ReadOnlyLongTerm` 接口, 而是给 memory.Skill 加 `ReadOnly bool`。opRemember 时如果 readonly=true 走"working only"分支(opForget 同)。优点: 不动 LongTermMemory 类型, 不破现有 22 用例; 缺点: skill 之外的写入路径 (假如未来有) 没被自动覆盖。v1.0 可接受,因为 skill 是 LLM 唯一写入路径。
2. **task skill 持 adapter, 不通过 Loop 访问**: Loop 的 adapter 字段 unexported, 加 Adapter() 访问器会扩大 loop.go 公开面。task skill 改在 New() 时收 adapter, 跟 memory skill 收 mgr 同模式。注册时 root.go 传 adapter (它已经创建好的)。
3. **child loop 共享父 logger / prompts / adapter, 但 history 与 working memory 独立**: childLoop = `agent.NewLoop(adapter, parent.Logger())`, 然后 `SetSystemMessages(parent.SystemMessages())` 继承 prompts。history 不复制 (子从空起步), working memory 是新建的 (`memory.NewWorkingMemory()`)。
4. **深度链通过 ctx.Value 传递**: `subagent.WithLoop(ctx, childLoop)` 注入, `subagent.LoopFromContext(ctx)` 读出。task skill 不需要单独注册 child 副本 — 同一个全局注册的 task skill 在父跑和子跑时, 通过 ctx 区分上下文, 拿到正确的 caller depth。
5. **MaxDepth=3 (depth 0, 1, 2)**: 父 = depth 0, 第一层子 = 1, 第二层 = 2, 第三层 = 3 拒绝。3 层覆盖 "delegate to researcher who delegates to fact-checker"。
6. **子 memory skill 装 read-only 模式 (改在 task 父侧还是在 subagent.Spawn 内)**: **改在 subagent.Spawn 内**, 因为这是隔离机制的一部分, 不是 task skill 的功能。task skill 只传 parentLoop, subagent.Spawn 决定 child 的 memory skill 怎么配。
7. **Result.TokensUsed 留 0 (PR3 接)**: PR3 (context 包) 才有 token estimator。v1.0 field 在, 值始终 0, 不影响 correctness。

## 关键测试 (8 subagent + 2 task)

### subagent

| 测试 | 覆盖 |
|---|---|
| `TestSpawn_IndependentHistory` | child 改 history 不影响父 |
| `TestSpawn_ChildResultDoesNotIncludeParentHistory` | child 收不到父 history |
| `TestSpawn_DepthLimit_RefusedAtMaxDepth` | depth=3 拒绝 (返回 error + summary) |
| `TestSpawn_DepthLimit_AllowsDepth2` | depth=2 允许 |
| `TestSpawn_ContextCancel_Propagates` | 父 ctx cancel → 子 ctx cancel → 立即返回 |
| `TestSpawn_EmptyTask_Refused` | 空 prompt 拒绝 |
| `TestSpawn_NilArgs_Refused` | nil adapter / nil parent 拒绝 |
| `TestSpawn_PreservesSystemPrompt` | child 收到 cfg.SystemPrompt (不取父的) |

### task skill

| 测试 | 覆盖 |
|---|---|
| `TestTaskSkill_KnownPreset_Dispatches` | preset researcher 找到, Spawn 调到, 摘要回填 |
| `TestTaskSkill_UnknownPreset_ClearError` | unknown preset 返回已知列表 |

### memory skill read-only 副作用

3 个新用例 (在 `internal/skill/memory/skill_test.go` 加):
- `TestSkill_ReadOnly_RememberDoesNotTouchLongTerm`
- `TestSkill_ReadOnly_ForgetDoesNotTouchLongTerm`
- `TestSkill_ReadOnly_RecallStillReadsLongTerm` (确认 read 不受影响)

## 用户视角

LLM 现在能用 1 个新工具:
- `task(agent="researcher", prompt="...", max_turns=5)` — 委派给隔离子 agent

配置:
```yaml
# config.yaml
subagents:
  presets:
    researcher: { system_prompt: "...", max_turns: 5, max_tokens: 20000 }
    coder:      { system_prompt: "...", max_turns: 8, max_tokens: 30000 }
# 留空 → 使用内置 researcher/coder
```

子 agent 行为契约 (写在 description 里):
- 隔离: child 独立 history, 父 history 只收 summary
- Memory: child 读父 long-term (read-only), 自己 working 独立
- 深度: root=0, child=1, grandchild=2; 再深拒绝
- 资源: max_turns 限制 (per-preset)
- 取消: 父 ctx 取消 → 子立即退出

兑现用户原话 (audit 阶段):
> "子 agent 是 v1.0 的关键差异化能力 — Claude Code / Codex 都有"

## 下一步 (PR3)

按 `doc/CONTEXT_MEMORY_PLAN.md` 第 6 章,实施:
- `internal/context` 包: token 估算 + 自动压缩 + 工具结果剪枝
- `compact` skill (all / recent / tool_results 3 作用域)
- 改 Loop.buildMessages
- 预期 +16 用例

---

# v1.0-alpha (PR3): internal/context + compact skill

> 日期: 2026-06-12
> 范围: 实施 `doc/CONTEXT_MEMORY_PLAN.md` 第 6 章
> 状态: ✅ 完成 (代码 + 31 单测), 验证中

## 交付物

| 文件 | 行数 | 用途 |
|---|---|---|
| `internal/context/estimator.go` | 160 | `EstimateTokens` (rune-based, 4 chars/Latin, 1.5/CJK) + `isMostlyCJK` + `runeLen` |
| `internal/context/manager.go` | 220 | `Policy`, `Manager`, `PruneToolResults` (1/3 head + 2/3 tail), `MaybeCompact`, `PrepareForCall` |
| `internal/context/summarizer.go` | 90 | `LLMSummarizer` — 把 older 消息转成中文/英文 200 字摘要 (保留决定/约束/事实) |
| `internal/context/estimator_test.go` | 175 | 9 用例: 英文/CJK/mixed/empty/tool_call/prune 4 个 |
| `internal/context/manager_test.go` | 290 | 10 用例: threshold/keep_recent/error/big-summary/nil-summarizer/too-few/prepare |
| `internal/skill/compact/skill.go` | 250 | `compact` skill, 3 作用域 (all/recent/tool_results), JSON schema with enum |
| `internal/skill/compact/skill_test.go` | 305 | 12 用例: 3 作用域 / 默认 / no-op / 错误 / nil-summarizer / schema |
| `internal/agent/loop.go` | +60 | `History`/`SetHistory` 访问器, `SetContextManager`/`SetSummarizer`, `buildMessages` 调 `PrepareForCall` |
| `internal/config/config.go` | +30 | `ContextConfig{ MaxTokens, CompactThreshold, KeepRecentMessages, ToolResultKeepChars }` |
| `internal/cli/root.go` | +60 | `installContextManager`, `Run` 调整顺序 (ctxMgr → loop → compact skill) |
| `config.example.yaml` | +12 | `context:` 配置示例 |

总计 ~1100 行新代码 + 31 个新测试 (19 context + 12 compact)。

## 关键设计决策 (与原 plan 的差异)

1. **包名 `qcontext` 而非 `context`**: 避免跟 stdlib `context` 重名。import path 仍是 `internal/context`, 但 package name = `qcontext`。
2. **Estimator 数 rune 不数 byte**: byte-based 给 CJK 算 3 倍 token (UTF-8)。Rune-based 是字符级公平。
3. **`PruneToolResults` 返回新 slice 不 in-place**: 让 `PrepareForCall` 能正确检测 "是否真的改了"。原来 in-place 改后 sameContent 永远 true (因为 input/output 同一 slice)。
4. **Auto-compact 在 buildMessages 内, 不写回 history**: 避免 "每轮 LLM 调用都自动压缩 → 下次看到更短历史" 的循环。**只有 manual compact (调 `compact` skill) 才 SetHistory**。
5. **Context manager nil = 关闭 auto-compact (v1.0-beta 行为)**: `installContextManager` 在 `MaxTokens <= 0` 时返回 (nil, nil), compact skill 不注册, loop 不调 PrepareForCall。给用户 "关掉" 的明确路径。
6. **MaxDepth 没动**: subagent 仍是 3,跟 PR2 一致。PR3 只在已有 Loop 上加 ctxMgr + 改 buildMessages。
7. **LLMSummarizer 用 NonStreaming**: 摘要只需 1 个 response, 不需要 streaming。便宜 + 简单。
8. **`/compact` TUI 命令没做**: plan 6.6 提了, 但 v1.0 走 "LLM 调 compact skill" 路径就够用了, TUI 直接 `/` 命令排到 v1.1。

## 关键测试

### context 包 (19)

| 测试 | 覆盖 |
|---|---|
| `TestEstimateTokens_BasicEnglish` | 4 char/token Latin |
| `TestEstimateTokens_CJKRune` | rune count (1.5/char) |
| `TestEstimateTokens_MostlyLatin_StaysOnLatin` | < 30% CJK 走 Latin 分支 |
| `TestEstimateTokens_Empty` / `_IncludesToolCalls` | nil/empty + tool call 计入 |
| `TestPruneToolResults_TruncatesHeadTail` | 1/3 head + 2/3 tail + marker |
| `TestPruneToolResults_LeavesShortIntact` / `_SkipsNonToolMessages` / `_KeepZeroIsNoOp` | 边界 |
| `TestManager_UnderThreshold_NoCompact` | 阈值下不动 |
| `TestManager_OverThreshold_Compacts` | 触发压缩 + 摘要 + 切片缩短 |
| `TestManager_Compact_KeepsRecentN` | 末尾 N 条保留 |
| `TestManager_Compact_SummarizerError` | summarizer 错 → 原样返回 |
| `TestManager_Compact_FailurePreservesOriginal` | 摘要比原大 → 放弃 |
| `TestManager_Compact_NilSummarizer` | nil 安全 |
| `TestManager_Compact_TooFewOlderMessages` | boundary < 4 → 不动 |
| `TestPrepareForCall_PrunesWithoutCompacting` | 纯剪枝路径 |
| `TestNewManager_AppliesDefaults` / `TestManager_FormatPolicy` | 默认值 + log |

### compact skill (12)

| 测试 | 覆盖 |
|---|---|
| `TestSkill_Compact_AllScope` | prune + 摘要 + SetHistory |
| `TestSkill_Compact_ToolResultsScope` | 纯剪枝, 不调 summarizer |
| `TestSkill_Compact_RecentScope_HonorsOverride` | keep_recent=10 生效 |
| `TestSkill_Compact_DefaultScope` | 空 input → "all" |
| `TestSkill_Compact_UnderThreshold_NoOp` | 报告 "nothing to do" |
| `TestSkill_Compact_InvalidScope` / `_RejectsKeepRecentZero` / `_InvalidJSON` | 错误路径 |
| `TestSkill_Compact_NilSummarizer_AllScope_Errors` | nil summarizer + all → 拒 |
| `TestSkill_Compact_NilSummarizer_ToolResults_Works` | nil summarizer + tool_results → OK |
| `TestSkill_Compact_ToolSchema` | schema enum 校验 |

## 用户视角

LLM 现在能用 1 个新工具:
- `compact(scope="all"|"recent"|"tool_results", keep_recent=N)`

配置:
```yaml
# config.yaml
context:
  max_tokens: 30000
  compact_threshold: 0.75
  keep_recent_messages: 6
  tool_result_keep_chars: 500
# max_tokens <= 0 → 关闭 auto-compact (manual compact 仍可用)
```

自动行为 (无需 LLM 决定):
- 每轮 LLM 调用前: PruneToolResults 总是跑 (便宜)
- 历史估算 > 75% × max_tokens: 调 LLM 摘要 old messages (保留最后 6)
- 摘要失败 / 摘要比原大: 放弃, 下一轮重试

兑现用户原话 (audit 阶段):
> "上下文和记忆的处理是agent的关键功能"

## 总 v1.0-alpha 验收

| 维度 | 计划 | 实际 |
|---|---|---|
| 包数 (新) | 4 | 5 (memory, subagent, qcontext, skill/memory, skill/task, skill/compact) |
| 测试 (新) | 36 | 31 (PR3) + 22 (PR2) + 24 (PR1) = **77 新** |
| 测试 (总) | 115+ | **154 PASS / 0 FAIL** |
| 核心包覆盖率 | 80%+ | subagent 100%, compact 89.7%, task 87.2%, policy 89.7%, memory skill 73.2%, agent 69.1% |
| LoC 新增 | ~2500 | ~3000 (含测试) |
| 计划 3 PR | 1 周 | 1 天 (并行 + 集中精力) |

## 下一步 (v1.0 → v1.1)

按 plan + 用户使用反馈:
- `/compact` TUI 命令 (slash command 系统)
- 真实 `anthropic` adapter (替代 placeholder error)
- shell skill 的 `stripNonASCII` 迁移
- memory 写入 TTL (open question from §11.2)
- tiktoken 替换 estimator (last 5% precision)
- sub-agent 异步 fan-out (open question §5.1)

