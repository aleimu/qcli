# qcli — AI 命令行工具

> 这是 [README.md](README.md) 的中文版本。英文版是规范版本，中文版可能略有延迟。

一个最小化、可扩展的 AI 编程助手 CLI 工具。用 Go 编写，干净的 ReAct / Agent Loop 架构，可插拔的 LLM 后端，带沙箱的 skill 系统。灵感来自 [Claude Code](https://docs.anthropic.com/en/docs/claude-code) 和 OpenAI Assistants function-calling 协议。

> **当前状态**：v0.7 — 工具调用、ESC 取消、skill 沙箱、Plan C 混合流式、非交互式 `-chat` 模式、27 个测试用例全部稳定。详见 [`doc/PROGRESS.md`](doc/PROGRESS.md)。

---

## 亮点

- **Agent Loop** — 完整 ReAct：`用户输入 → LLM → tool_use → Skill → 结果 → LLM → …` 直到模型返回文本。
- **可插拔 LLM 适配器** — OpenAI 兼容 HTTP（`/v1/chat/completions`）和用于测试的 Mock。Anthropic 是桩。
- **流式 + 非流式** 双路径；agent loop 用非流式避免 SSE 竞态（参数还在传输中就检测到 tool_calls）。
- **沙箱化 skills** — `file` 和 `shell` 遵守从 `config.yaml` 加载的路径策略（内置默认黑名单：SSH 密钥、AWS 凭据、Windows 系统目录、`/etc` 等）。
- **ESC 真的能取消** 正在进行的请求 — goroutine 被通知停止，2 秒内用户返回到 prompt。
- **配置分层** — `config.yaml` → 环境变量 → CLI flag。可预测、可调试。
- **27 个单元测试**，包括一个 wire 格式回归测试，锁定 OpenAI / MiniMax 要求的嵌套 `tool_calls[].function.*` 结构。
- **非交互式 `-chat` 模式** —— 单次 turn 跑完写入 stdout 后退出。无 TUI、无日志噪音。脚本化与冒烟测试利器。Plan C 流式通过 `-streaming` 开启。

---

## 快速开始

```bash
cd qcli
go build -o qcli.exe ./cmd/qcli      # 编译
./qcli.exe --provider=mock           # 用离线的 mock LLM 跑
./qcli.exe                           # 用 config.yaml 的默认配置跑
```

首次运行会从工作目录读取 `config.yaml`。编辑它指向你喜欢的 OpenAI 兼容端点（MiniMax、DeepSeek、OpenRouter、本地 llama.cpp 等）。

### 典型会话

```
> Run a shell command to list files in the current directory. Use the tool.
<模型思考后调用>
[TOOL] calling skill "shell" with input {"command":"ls -la"}
[TOOL] shell result: total 12 ...
<模型总结输出>
> write a fun fact to tmp/fun_facts.txt
<模型调用 file skill>
[TOOL] calling skill "file" with input {"operation":"write","path":"tmp/fun_facts.txt",...}
[TOOL] file result: File written successfully
> exit
Goodbye!
```

按 **ESC** 中断正在运行的轮次。

---

## CLI 参数

| 参数 | 默认 | 描述 |
|---|---|---|
| `--provider` | `mock`（如果 `config.yaml` 中没有 `provider:`） | LLM 后端：`openai`、`mock`。（Anthropic 当前回退到 mock） |
| `--model` | 从 config / `OPENAI_MODEL` | 模型名。例如 `gpt-4o`、`MiniMax-M2.7-highspeed` |
| `--base-url` | 从 config / `OPENAI_BASE_URL` | API 基础 URL |
| `--api-key` | 从 config / `OPENAI_API_KEY` | API 密钥（覆盖环境变量） |
| `--debug` | `false` | 把日志级别设为 DEBUG |
| `--log-file` | 从 config / `app.log` | 结构化日志输出位置 |
| `--config` | `config.yaml` | 配置文件路径 |
| `--chat "<msg>"` | （TUI 模式） | 非交互式：单次 turn 跑完 `<msg>` 后退出，跳过 TUI。支持流式。适合脚本化与冒烟测试 |
| `--streaming` | `false` | `-chat` 模式下强制开启 Plan C 流式（覆盖 `config.yaml` 中的 `llm.streaming`） |

`--debug` 和 config 中的 `log_level: debug` 等价。

### 环境变量

| 变量 | 作用 |
|---|---|
| `OPENAI_API_KEY` | OpenAI API 密钥 |
| `OPENAI_MODEL` | OpenAI 模型名 |
| `OPENAI_BASE_URL` | OpenAI 基础 URL（任何 OpenAI 兼容服务） |
| `ANTHROPIC_API_KEY` | 预留给未来的 Anthropic 适配器 |
| `PROVIDER`、`MODEL`、`BASE_URL`、`LOG_FILE`、`DEBUG` | 镜像对应的 flag |

### 配置优先级

**CLI flag > 环境变量 > `config.yaml`**（从高到低）。

---

## `config.yaml`

```yaml
# LLM provider
provider: "openai"
debug: true
log_file: "app.log"
log_level: debug
log_append: true            # true=追加，false=启动时覆盖

# OpenAI 兼容后端
openai:
  api_key: "sk-..."         # 或者设置 OPENAI_API_KEY 环境变量
  model: "gpt-4o"
  base_url: ""              # 留空用 api.openai.com

# Anthropic（桩 —— 在真适配器出来前回退到 mock）
anthropic:
  api_key: ""
  model: "claude-3-5-sonnet-20241022"

# Skill 沙箱 —— 限制文件写入并锁定 shell 的工作目录。
# 如果没有这个块，用内置默认黑名单。
# 把 deny_write: [] 可以完全关闭沙箱。
#
# sandbox:
#   base_dir: ""            # 留空 = 进程 cwd
#   deny_write: []          # 用你的列表替换默认
#   allow_write: []         # 可以覆盖 deny_write 的模式
```

### 自定义 Prompt

所有 system prompt 文本都在启动时从 `.md` 文件加载，所以你**不用重新编译**就能调整 qcli 行为。配置是一个目录，通过 `prompts.dir` 指定：

```yaml
prompts:
  dir: "./prompts"
```

如果 `prompts.dir` 留空，qcli 使用二进制内嵌的默认 fragment（v0.5 风格的简洁版）。设置后，qcli 从该目录读 `system.md` / `style.md` / `workflow.md`；每个文件作为一条 `system` 角色消息。缺失的文件会**静默**回退到内嵌默认。

`shipped` 的 `prompts/` 目录可以直接编辑 —— 改 6 条风格原则、加入项目特有的 workflow 步骤等。**重启 qcli** 即可生效。详见 `prompts/README.md`。

`.md` 文件可用的模板变量：`{{.OS}}` / `{{.ARCH}}` / `{{.CWD}}` / `{{.HOME}}` / `{{.GOVERSION}}` / `{{.SKILLS}}`。

### 内置默认黑名单

没有 `sandbox:` 块时，以下模式被禁止写入（读取不受限制）：

```
~/.ssh/**        ~/.aws/**       ~/.gnupg/**     ~/.kube/**
~/.docker/config.json   ~/.npmrc    ~/.pypirc       ~/.netrc
C:\Windows\**    C:\Program Files\**    C:\Program Files (x86)\**    C:\ProgramData\**
/etc/**          /var/log/**    /boot/**        /private/etc/**
```

模式支持 `~`（家目录）和 `**`（任意深度）。`allow_write` 列表可以重新打开。

---

## 项目结构

```
qcli/
├── cmd/
│   ├── qcli/main.go              # 入口、flag 解析、依赖注入
│   └── dump-req/main.go          # wire 格式诊断工具
├── internal/
│   ├── agent/loop.go             # 核心 ReAct 循环（+ loop_test.go）
│   ├── config/config.go          # YAML + 环境变量加载器
│   ├── llm/
│   │   ├── adapter.go            # Adapter 接口 + 类型
│   │   ├── openai.go             # OpenAI HTTP / SSE 适配器
│   │   ├── mock.go               # 离线 mock
│   │   ├── openai_test.go        # 5 个用例，含 wire 格式回归
│   │   └── mock_test.go          # 4 个用例
│   ├── skill/
│   │   ├── skill.go              # Skill 接口
│   │   ├── registry.go           # 全局注册表（+ Unregister 供测试）
│   │   ├── shell/shell.go        # shell 命令执行
│   │   ├── file/file.go          # 文件读 / 写
│   │   └── policy/
│   │       ├── policy.go         # PathPolicy + glob 匹配
│   │       └── policy_test.go    # 8 个用例
│   ├── logging/logger.go         # 结构化日志，文件支持
│   └── ui/
│       ├── tui.go                # 控制台 TUI + 每轮 ctx 取消
│       ├── esc_windows.go        # GetAsyncKeyState 轮询
│       └── esc_unix.go           # 空操作桩
├── doc/
│   ├── PROGRESS.md               # 详细开发历史
│   ├── DESIGN.md                 # 设计文档
│   └── TOOL_CALL_PLAN.md         # 工具调用方案
├── config.yaml
├── README.md                     # 英文版
├── readme_cn.md                  # 本文件
└── LICENSE
```

---

## 常用命令

### 编译

```bash
go build -o qcli.exe ./cmd/qcli      # 主二进制
go build -o dump-req.exe ./cmd/dump-req  # wire 格式诊断
go build ./...                       # 全部包
```

### 测试

```bash
go test ./...                        # 全部测试
go test -v ./internal/agent/...      # 单包，详细
go test -run TestOpenAI_NonStreaming_NestedToolCall_WireFormat ./internal/llm/...
```

wire 格式测试是要在改了 `internal/llm/types.go` 或 adapter 序列化路径时重跑的。它是回归测试 —— 锁定了之前让 MiniMax 在每第二轮返回 HTTP 500 的那个 bug。

### 静态检查

```bash
go vet ./...
```

### 运行

```bash
./qcli.exe                            # 用 config.yaml
./qcli.exe --provider=mock            # 离线测试
./qcli.exe --debug                    # 启用 DEBUG 日志到 app.log
./qcli.exe --config=/path/to/other.yaml
echo "列出文件" | ./qcli.exe          # stdin 单次输入
```

### 跑诊断工具

`cmd/dump-req` 是个独立工具，绕过 TUI 和 Agent Loop，把硬编码的两轮 tool_call 序列直接打出来，并把完整请求 / 响应体写到 stdout。任何 OpenAI 兼容 API 出问题时用它 —— 是定位 wire 格式问题最快的方式。

```bash
go build -o dump-req.exe ./cmd/dump-req
./dump-req.exe
```

---

## 开发

### 添加新 skill

1. 在 `internal/skill/<name>/<name>.go` 创建文件。
2. 实现 `internal/skill/skill.go` 中的 `Skill` 接口：
   ```go
   type Skill interface {
       Name() string
       Description() string
       Execute(ctx context.Context, input string) (string, error)
       ToolSchema() llm.ToolDefinition
   }
   ```
3. 在 `cmd/qcli/main.go` 中现有的 `shell.New()` 和 `file.New()` 之后注册：
   ```go
   skill.Register(myskill.New())
   ```
4. （可选）如果你的 skill 涉及文件系统，实现 `internal/skill/policy` 感知检查。用 `policy.Global().CanWrite(absPath)`。

### 添加新 LLM 适配器

1. 在 `internal/llm/` 创建一个结构体实现 `Adapter` 接口：
   ```go
   type Adapter interface {
       Stream(ctx context.Context, messages []Message, tools []ToolDefinition) (<-chan Chunk, context.CancelFunc, error)
       NonStreaming(ctx context.Context, messages []Message, tools []ToolDefinition) ([]ToolCall, string, error)
       Name() string
   }
   ```
2. `internal/llm/types.go` 中的 `Message`、`ToolCall`、`Chunk`、`ToolDefinition` 是提供商无关的；按你的后端 wire 格式序列化它们。
3. 在 `cmd/qcli/main.go` 的 `switch effectiveProvider` 块里接上新的 adapter。

### 代码风格

- 除了标准库 + `gopkg.in/yaml.v3`（用于 config 解析），没有外部 HTTP 客户端。SSE 用 `bufio.Scanner` 手写解析。
- Skill 在坏输入时不能 panic —— 返回错误字符串让 LLM 决定下一步。
- 用 `exec.CommandContext`（不是 `exec.Command`）让 ESC 和 context 取消能传到子进程。

### 调试技巧

- 设置 `log_level: debug` 和 `log_file: app.log`（或者传 `--debug`）。每个 HTTP 请求体和响应都会写日志。
- 每个请求体前 800 字节会写到日志。多轮 tool call 的请求体可能超过这个长度 —— 用 `./dump-req.exe` 看完整 body。
- 如果模型吐了合法的 tool call 但下一轮失败，跑一下 `TestOpenAI_NonStreaming_NestedToolCall_WireFormat` 测试。如果挂了，wire 格式已经回归。

---

## 打包

### 跨平台

标准 Go 工具链能编译到任何目标：

```bash
GOOS=linux   GOARCH=amd64 go build -o dist/qcli-linux-amd64    ./cmd/qcli
GOOS=darwin  GOARCH=arm64 go build -o dist/qcli-darwin-arm64   ./cmd/qcli
GOOS=windows GOARCH=amd64 go build -o dist/qcli-windows-amd64.exe ./cmd/qcli
```

没有 cgo 依赖，没有超出 `exec` 和 `user32.dll`（仅 Windows，用于 ESC 键轮询）的系统调用。二进制是单个静态可执行文件。

### 嵌入配置

`config.yaml` 在运行时读取，不嵌入。要发单文件二进制，把 `config.yaml` 拷到可执行文件旁边，或者用 `go:embed`（目前没用到）。开发时用 cwd 相对路径最方便。

### Vendoring（可选）

```bash
go mod vendor        # 填充 ./vendor（本仓库已经做了）
go build -mod=vendor ./cmd/qcli
```

本仓库的 `vendor/` 目录已经 check in，让隔离沙箱里也能编译。

### 版本号

`git describe --tags` 是规范来源。目前没有 `VERSION` 文件或构建时 ldflags 注入。如果发二进制，用 `git tag v0.5`，`git describe` 会输出像 `v0.5-3-g82b933e` 这样的字符串。

---

## 日志

每轮产生带时间戳、按来源标记的输出。`log_level: debug` 时，文件会显示完整的请求 / 响应：

```
[2026-06-11 18:00:00.000] [INFO ] [USER] 列出文件
[2026-06-11 18:00:00.001] [DEBUG] [AGENT] messages to LLM (1), tools (2)
[2026-06-11 18:00:00.001] [DEBUG] [OPENAI] request body: {"messages":[...]}
[2026-06-11 18:00:01.234] [INFO ] [LLM ] ...模型输出...
[2026-06-11 18:00:01.235] [INFO ] [TOOL] calling skill "shell" with input {"command":"ls"}
[2026-06-11 18:00:01.500] [RESULT] [TOOL] shell result: ...
[2026-06-11 18:00:02.000] [INFO ] [LLM ] 最终文本答案
```

模型的文本通过 `StreamWrite` 在 stdout 上不带时间戳地交错输出，终端保持干净。

---

## 架构注解

### 为什么用 NonStreaming 调 tool call？

`Stream` 一收到 chunk 就返回。LLM 发出 `tool_call` 结束原因时，模型可能还在流式传 `function.arguments` 的下一个 delta。在 `finish_reason` 处取消会截断参数。当前实现调 NonStreaming 做 tool call，留着独立的（当前没用上的）Stream 路径给未来用。详见 `internal/llm/openai.go` 和 `TestOpenAI_Stream_SSEBasicText` 测试的 SSE 解析器。

### 为什么用全局 skill 注册表？

CLI 是单进程单配置，没有按请求注入 skill 的用例。全局注册表是刻意的简化选择。如果需要插件加载，v0.5 加的 `Unregister` 方法除了测试隔离，也支持动态（取消）注册。

### 为什么 `policy.Global()` 是单例？

同理。CLI 启动时加载一次沙箱策略。单例是不用依赖注入就能让 skill 拿到策略的最简单方式。

---

## 测试

22 个单元测试，全部快速（没有真实网络调用）：

| 包 | 文件 | 用例数 |
|---|---|---|
| `internal/agent` | `loop_test.go` | 5（多轮 ReAct、中途取消、tool 错误、未知 skill、stripThinkTags） |
| `internal/llm` | `openai_test.go` | 5（快乐文本、tool call、HTTP 500、**wire 格式**、SSE 基础） |
| `internal/llm` | `mock_test.go` | 4（无 tool、有 tool、tool 之后、stream 取消） |
| `internal/skill/policy` | `policy_test.go` | 8（SSH 拦截、Windows 系统、/tmp 放行、allow 覆盖、~、绝对路径、doublestar、SetGlobal nil） |

wire 格式测试（`TestOpenAI_NonStreaming_NestedToolCall_WireFormat`）跑一个 `httptest.Server`，发一个合成的两轮消息序列，断言 `tool_calls[0].function.name`（不是 `tool_calls[0].name`）在发出的 body 里存在。这个测试能抓住我们花了半天人工诊断的 MiniMax HTTP 500 bug。

---

## 许可

MIT。

## 参考

- https://tonybai.com/2026/01/08/how-claude-code-works/