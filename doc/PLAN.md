# qcli 改进计划 (v0.6+)

> **背景**: v0.5 hardening + v0.6 streaming 已落地(commit `046f432`)。本计划承接
> 之后的迭代,分三个 PR 推进。每个 PR 独立可合,出问题可回滚一个。
>
> **基线**: `046f432` (master),`feature/pr0-safety` 已开。

---

## 顺序与依赖

```
PR0 (safety)            ── 无外部依赖,基线修复
   └─► PR1 (robustness)  ── 假定 PR0 已合
         └─► PR2 (refactor+coverage)  ── 假定 PR1 已合
```

---

## PR0 — 安全 + 显式行为 (safety)

**目标**: 消除"现在能跑但配置即可能误用"的隐患。**纯防御性改动**,无新功能、无协议变更。

### P0 改动

| # | 文件 | 改动 | 理由 |
|---|---|---|---|
| 1 | `config.yaml` (本地,gitignore 中) | `api_key` 改为 `""`,加注释指引用 `OPENAI_API_KEY` env | 防止 key 写进文件后被编辑器/截图/打印误传播 |
| 2 | `cmd/qcli/main.go:122-144` | Anthropic case 检测到 `provider=anthropic` 时打 stderr 警告 + 退出码 2,不再 silently 用 Mock | 防止"配了 anthropic 以为是真"的误解 |
| 3 | `internal/skill/policy/policy.go` | `expandPatterns` 过滤空字符串;`matchAny` 跳过空 pattern | 防 footgun: `deny_write: [""]` 一行废掉所有写入 |
| 4 | `internal/config/config.go:71-74` | `AnthropicConfig` 加 `BaseURL string`;`envOverrides` 加 `ANTHROPIC_BASE_URL` | 与 OpenAI 对齐,支持代理中转 |
| 5 | `cmd/qcli/main.go:122` Anthropic case | 读取 `cfg.Anthropic.BaseURL` | (配套 #4) |

### 测试

- `policy_test.go` 加 2 用例: `TestPolicy_EmptyPattern_Ignored` (空 pattern 不匹配任何路径) +
  `TestPolicy_EmptyPatternInUserList_DoesNotDenyAll`
- `config_test.go` (新): 1 用例 `TestEnvOverride_AnthropicBaseURL`

### 验收

- `go build ./...` 干净
- `go vet ./...` 干净
- `go test ./...` 全过(预计 27 + 3 = **30 用例**)
- Anthropic 配错时退出码 2,stderr 有清晰提示
- `matchGlob("", "/anywhere")` 返回 `false`

---

## PR1 — 鲁棒性 (robustness)

**目标**: 在网络抖动、模型发了多 tool_call、长会话把 history 撑爆这些 corner case 下不崩、不丢数据、不浪费 token。

### P0 改动

| # | 文件 | 改动 | 理由 |
|---|---|---|---|
| 1 | `internal/agent/loop.go:188` (Run) | 一次性处理 LLM 返回的所有 tool_calls: 1 个 assistant msg 带 N 个 tool_calls + N 个 tool 消息 + 1 次续接 LLM | 现在 `tc := toolCalls[0]` 丢并行 |
| 2 | `internal/agent/loop.go:350+` (runTurn) | 同上重构 | 同上 |
| 3 | `internal/llm/openai.go:93` | 自定义 `http.Client{Timeout: 60s}`;非 Stream 路径对 429/502/503/504 退避重试 2 次(0.5s, 1.5s) | 防 SSE 挂死;防一次抖动就断 |
| 4 | `internal/agent/loop.go` | 加 `MaxHistoryMessages int` (默认 50);`Run` / `RunOnce` 入口处裁剪旧消息,system prompt 始终保留 | 防上下文窗口溢出 |
| 5 | `internal/skill/file/file.go:91` | `default: return "", fmt.Errorf("unknown operation %q", args.Operation)` | 未知 op 静默成功是 bug |
| 6 | `internal/skill/shell/shell.go:46` | `if cmd == "" { return "", fmt.Errorf("empty command") }` | 同上 |
| 7 | `internal/llm/openai.go:131` | `json.Unmarshal(rawChoices, &choices)` 改为 `_ , err := json.Unmarshal(...); if err != nil { log.Warn; return err }` | 防止脏 JSON 静默走通 |

### 测试

- `loop_test.go` 加 3 用例:
  - `TestLoop_Run_MultipleToolCalls_AllExecuted` — 模型发 2 个并行的 file read,都跑
  - `TestLoop_RunOnce_HistoryTruncated` — MaxHistory=3 时,第 4 轮裁剪到 3
  - `TestLoop_Run_ToolFailure_DoesNotPoisonHistory` — 工具错误后 LLM 能继续对话
- `openai_test.go` 加 2 用例:
  - `TestOpenAI_NonStreaming_RetriesOn429` (httptest server 第 1 次 429,第 2 次 200)
  - `TestOpenAI_NonStreaming_RespectsTimeout` (server 故意 hang,client 1s 超时)

### 验收

- `go build ./...` 干净
- `go vet ./...` 干净
- `go test ./...` 全过(预计 30 + 5 = **35 用例**)
- 跑真实 minimax 调 1 次带并行 tool_call 的 prompt,看 result 中两条 tool_result 都到位
- 长会话(40 轮)后 `-chat -streaming=false` 单次 LLM 请求 payload 体积稳定

---

## PR2 — 重构 + 测试覆盖 (refactor + coverage)

**目标**: 消除代码重复,把测试覆盖的 6 个 0-测试包补齐。**纯结构改动**,对外部行为零影响。

### P0 改动

| # | 文件 | 改动 | 备注 |
|---|---|---|---|
| 1 | `internal/llm/types.go` | 加 `NewFunctionTool(name, desc, params) ToolDefinition` 构造器 | 消 7 处嵌套 struct 复制 |
| 2 | 全 codebase | 把 `ToolDefinition{Type:"function", Function:struct{...}{...}}` 全替换为 `llm.NewFunctionTool(...)` | 涉及 `openai.go`, `mock.go`, `dump-req/main.go`, `loop_test.go`, `file.go`, `shell.go` |
| 3 | `cmd/qcli/main.go` (267 行) | 抽 `internal/cli/root.go` (flag+config 装配, ~150 行) + `internal/cli/chat.go` (runChatMode + hooks, ~70 行);`main.go` 剩 ~50 行胶水 | main.go 拆细,各模块可独立单测 |
| 4 | `internal/config/config_test.go` (新) | 4 用例: `TestLoad_MissingFile_ReturnsEmpty` / `TestLoad_YAMLOverridesDefaults` / `TestEnvOverride_OPENAI_API_KEY` / `TestApplyFlags_HighestPriority` |
| 5 | `internal/logging/logger_test.go` (新) | 2 用例: `TestLogger_ConcurrentWriteNoRace` (-race) / `TestLogger_FileAppendVsOverwrite` |
| 6 | `internal/skill/registry_test.go` (新) | 2 用例: `TestRegister_DuplicateName_Panics` / `TestUnregister_RemovesFromList` |
| 7 | `internal/skill/file/file_test.go` (新) | 3 用例: `TestExecute_ReadMissingFile_Errors` / `TestExecute_WriteBlockedBySandbox` / `TestExecute_JSONMalformed_Errors` |
| 8 | `internal/skill/shell/shell_test.go` (新) | 2 用例: `TestExecute_CwdLocked` (policy.BaseDir 生效) / `TestExecute_ContextCancel` (context 取消时子进程退出) |
| 9 | `internal/ui/esc_test.go` (新) | 1 用例: 跨平台 ESC 行为差异文档化(Windows 模拟, Unix 跳过) |  |

### 验收

- `go build ./...` 干净
- `go vet ./...` 干净
- `go test -race ./...` 全过(预计 35 + 14 = **49 用例**)
- `go test -cover ./...` 覆盖率目标: **核心包(agent, llm, policy) ≥ 70%**, 整体 ≥ 50%
- 拆 main.go 后 `cmd/qcli/main.go` 行数 < 60
- 真实 minimax 跑 1 个 prompt,行为与重构前一致

---

## 风险与回滚

| PR | 风险 | 回滚方式 |
|---|---|---|
| PR0 | 极低,纯防御 | `git revert <commit>` |
| PR1 | 中,并行 tool_call 改造可能撞到模型把多 call 塞进 1 消息的边界;retry 可能掩盖持续性服务端故障 | 先在 mock 跑,再 minimax 跑;回滚整 commit |
| PR2 | 低,机械重构;但拆 main.go 可能让 env 装配路径走偏 | `git revert <commit>` 即可,`main.go` 之前就工作 |

---

## 不在本计划内 (后续)

- 真实 Anthropic adapter (P1, 400 行量级)
- TUI 行编辑/历史 (P2, 用 `tcell` 重写 TUI)
- Slash commands (`/help`, `/clear` 等)
- token 用量统计 + budget 监控
- GitHub Actions CI
- `go.mod` 占位 module path 改真名
- LICENSE 文件
- `app.log` 改用 stderr rotation
