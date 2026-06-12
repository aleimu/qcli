# qcli MVP 设计文档

> 文档版本：v0.1-draft
> 更新日期：2026-06-11
> 状态：MVP 已完成

---

## 1. 项目概述

**项目名称**：qcli
**类型**：AI CLI 工具（Codex 风格）
**目标**：实现一个最小可用的 Agent-Loop / ReAct CLI，支持流式输出、Tool Call、ESC 中断

### 核心能力

- Agent Loop：LLM 调用 → 解析 tool_use → 执行 Skill → 回填结果 → 继续调用 LLM
- 流式输出：实时展示 LLM 响应，无需等待完整生成
- ESC 中断：停止当前流，立即进入输入模式
- 配置体系：config.yaml / 环境变量 / CLI flag 三级优先级

---

## 2. 项目结构

```
qcli/
├── cmd/
│   └── qcli/
│       └── main.go              # 入口，配置注入，flag 解析
├── internal/
│   ├── agent/
│   │   └── loop.go              # 核心 ReAct/Agent Loop
│   ├── llm/
│   │   ├── adapter.go           # LLM 接口定义（Message, Chunk, ToolCall）
│   │   ├── openai.go            # OpenAI 流式 adapter
│   │   ├── anthropic.go         # Anthropic adapter（预留）
│   │   └── mock.go               # Mock adapter（离线测试）
│   ├── skill/
│   │   ├── skill.go             # Skill 接口定义
│   │   ├── registry.go          # Skill 全局注册表
│   │   ├── shell/
│   │   │   └── shell.go         # shell 命令执行
│   │   └── file/
│   │       └── file.go          # 文件读写
│   ├── config/
│   │   └── config.go            # 配置加载（config.yaml / env / flag）
│   ├── logging/
│   │   └── logger.go           # 结构化日志
│   └── ui/
│       └── tui.go              # 控制台交互，流式展示，ESC 中断
├── config.yaml                  # 配置文件示例
├── go.mod
└── go.sum
```

---

## 3. 核心模块设计

### 3.1 LLM Adapter

**接口定义**（`internal/llm/adapter.go`）：

```go
// Message 对话消息
type Message struct {
    Role    string    // "user" | "assistant" | "system"
    Content string
    ToolCalls []ToolCall
}

// ToolCall LLM 生成的工具调用
type ToolCall struct {
    ID       string
    Name     string   // Skill 名称
    Input    string   // JSON 参数
}

// Chunk 流式响应块
type Chunk struct {
    Content  string
    ToolCall *ToolCall  // 非 nil 时表示需要执行工具
}

// LLMAdapter 接口
type LLMAdapter interface {
    Stream(ctx context.Context, messages []Message) (<-chan Chunk, context.CancelFunc)
}
```

**实现**：

| 文件 | Provider | 说明 |
|------|----------|------|
| `openai.go` | OpenAI 兼容 | 标准库 `net/http` + SSE 解析 |
| `anthropic.go` | Anthropic | 预留 |
| `mock.go` | Mock | 离线测试，支持模拟 tool_call |

### 3.2 Skill 系统

**接口定义**（`internal/skill/skill.go`）：

```go
type Skill interface {
    Name() string                     // 唯一标识
    Description() string              // 供 LLM 理解用途
    Execute(ctx context.Context, input json.RawMessage) (string, error)
}
```

**注册机制**（`internal/skill/registry.go`）：

```go
func Register(s Skill)
func Get(name string) (Skill, bool)
func List() []Skill
```

**内置 Skill**：

| Skill | 文件 | 功能 |
|-------|------|------|
| `shell` | `internal/skill/shell/shell.go` | 执行 shell 命令 |
| `file` | `internal/skill/file/file.go` | 文件读写 |

### 3.3 Agent Loop

**流程**（`internal/agent/loop.go`）：

```
while true:
    1. 调用 LLM.Stream(ctx, messages)
    2. 流式展示 chunk，直到收到 tool_call 或流结束
    3. 若有 tool_call：
         a. 执行 Skill 并获取结果
         b. 将结果追加到 messages
         c. 跳回步骤 1
    4. 若无 tool_call：
         输出最终文本，退出
```

**Turn 管理**：每个 user input 为一个 turn，支持在 turn 内多次 tool call。

### 3.4 配置体系

**优先级**（从高到低）：

```
CLI flag  >  环境变量  >  config.yaml  >  硬编码默认值
```

**config.yaml 示例**：

```yaml
# App 级别
provider: "openai"     # openai | anthropic | mock
debug: false
log_file: "app.log"

# OpenAI
openai:
  api_key: "sk-xxx"
  model: "MiniMax-M2.7-highspeed"
  base_url: "https://api.minimaxi.com"

# Anthropic
anthropic:
  api_key: "sk-ant-xxx"
  model: "claude-3-5-sonnet-20241022"
```

**环境变量**：

| 变量 | 说明 |
|------|------|
| `OPENAI_API_KEY` | OpenAI API Key |
| `OPENAI_MODEL` | OpenAI 模型 |
| `OPENAI_BASE_URL` | OpenAI 端点 |
| `ANTHROPIC_API_KEY` | Anthropic API Key |
| `ANTHROPIC_MODEL` | Anthropic 模型 |
| `PROVIDER` | 默认 provider |
| `MODEL` | 默认模型 |
| `DEBUG` | 调试模式 |

### 3.5 日志系统

**输出格式**：

```
2026-06-11 14:30:00 [LLM]    INFO   >>> turn=1 model=gpt-4
2026-06-11 14:30:01 [LLM]    INFO   stream chunk: "正在思考"
2026-06-11 14:30:02 [TOOL]    INFO   call=shell input="ls -la"
2026-06-11 14:30:02 [TOOL]    RESULT call=shell output="total 12\ndrwxr-xr-x 2 user user 4096 Jun 11 14:30 ..."
2026-06-11 14:30:03 [LLM]    INFO   turn=1 complete
```

**字段**：时间戳 | 来源（LLM / TOOL / UI） | 级别（INFO / DEBUG / RESULT） | 内容

### 3.6 TUI

**功能**：

- 启动时打印欢迎信息和 Skill 列表
- 流式展示 LLM 响应（逐字打印效果）
- 按 `ESC` 键中断当前流，进入输入模式
- 输入模式：显示 `>>> ` 提示符，读取用户输入

**ESC 检测**：在 Unix 上监听 `syscall.SIGINT`（Ctrl+C），Windows 上使用 `golang.org/x/sys/windows` 的 `SetConsoleMode`。

---

## 4. 设计决策

| 决策 | 说明 |
|------|------|
| 不依赖外部网络 SDK | 用标准库 `net/http` + SSE 解析实现 OpenAI 调用 |
| 不依赖 yaml.v3 | 手写 config.yaml 解析器 |
| Skill 接口返回 `string` | 简化错误处理，错误转为字符串 |
| `ToolCall.Input` 为 `string` | 传入 Skill 前由 adapter 负责 JSON 解析 |
| 最小依赖 | go.mod 只需 stdlib + anthropic SDK（可选） |

---

## 5. 已完成验证

- [x] `go build ./cmd/qcli` 编译通过
- [x] Mock provider 完整 tool call 流程
- [x] config.yaml + 环境变量 + CLI flag 三级配置
- [x] OpenAI 自定义 base_url 支持
- [x] Tool Call 完整流程（types、Skill.ToolSchema、Registry.GetSchemas、OpenAI SSE 解析、Agent Loop 集成）

---

## 6. 下一步功能设计

待定（本次会话将展开讨论）。

---

## 7. 使用示例

```bash
# 编译
cd qcli && go build ./cmd/qcli

# 使用 config.yaml 运行
./qcli

# 使用环境变量
export OPENAI_API_KEY=sk-xxx
export OPENAI_MODEL=MiniMax-M2.7-highspeed
./qcli --provider=openai

# 调试模式
./qcli --debug

# 指定日志文件
./qcli --log-file=qcli.log
```
