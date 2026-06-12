# qcli: 上下文与记忆管理 — v1.0 设计方案

> 文档版本: v1.0-draft
> 日期: 2026-06-12
> 状态: **设计阶段** — 待评审
> 目标版本: v1.0 ("qcli 上下文感知版")
> 关联文档: `PROGRESS.md` (v0.5–v0.9), `DESIGN.md` (MVP), `TOOL_CALL_PLAN.md`

---

## 0. 摘要 (TL;DR)

引入 **3 个新模块**,解决当前 qcli 三个关键痛点:

| 模块 | 痛点 | 一句话方案 |
|---|---|---|
| **`internal/memory`** | 长任务里"用户的约定"会被上下文窗口吞掉 | 双层记忆:工作(进程内) + 长期(文件持久化,跨会话) |
| **`internal/agent/subagent`** | 多步探索任务污染主上下文,LLM 开始"忘记"早期决定 | 同步子任务 — 子 agent 隔离执行,只回摘要 |
| **`internal/context`** | 长会话触发 LLM 上下文窗口,模型开始丢三落四 | 自动压缩 + 工具结果剪枝 + 显式 `/compact` |

**新工具 (skill)**: `memory` (5 动作) / `task` (子 agent 调度) / `compact` (显式压缩)

**新配置 (config.yaml)**: `memory:` + `context:` 两节

**新测试**: 预计 25+ 用例(3 个新包 + 3 个新 skill + 集成)

---

## 1. 背景与动机

### 1.1 三个具体痛点 (从 v0.9 实际使用中总结)

#### 痛点 A: "用户的项目约定被吞掉了"

```
[Turn 1]  user: 这个项目用 tabs 缩进、commit 前要跑 go test ./...
[Turn 5]  qcli 改了 8 个文件,全部用了空格缩进,且没跑 test
[Turn 8]  user: 你是怎么搞的?我不是说过用 tabs 吗?
[Turn 9]  qcli: 抱歉,我没有看到关于 tabs 的指令。
```

**根因**: Turn 1 早被 PR1-robustness 的 `truncateHistoryIfNeeded` 截掉了(默认 cap=50),后面 LLM 看不到。

#### 痛点 B: "长任务拖垮主上下文"

```
[Turn 1-20]  user 让 qcli 调研项目里所有 *.go 文件的 import 模式
[Turn 21]    qcli 累加了 20 轮 shell 输出 (每轮 ~2KB) → 上下文爆了
[Turn 22]    LLM 居然忘了 Turn 3 它自己定下的"只列绝对路径"约束
```

**根因**: 调研/试错类任务的中间产物(尝试 → 失败 → 换种思路)全留在主上下文里,但用户**不关心**这些细节,只关心"最后结论"。

#### 痛点 C: "上下文窗口在哪里?"

当前 `MaxHistoryMessages=50` 是一个**消息数**的硬切分,不是 token 数。问题:
- 50 条 system prompt + 文件内容工具结果 = 可能 30K tokens
- 50 条简短 "yes" / "next" = 可能 1K tokens
- **不同模型窗口不同**: gpt-4 是 8K, gpt-4-32k 是 32K, claude-3 是 200K
- **无法提前预警** 何时会丢上下文

### 1.2 业界做法 (参考但不抄)

| 产品 | 关键借鉴 | 我们怎么做 |
|---|---|---|
| **Claude Code** | Sub-agent 隔离 + 任务完成时强制"返回摘要" | ✅ 同步 `task` 工具,子 agent 结束必须 `Final Answer:` |
| **Cursor** | 自动 @-mention 把相关文件塞进上下文 | ⏸ v1.0 不做(需要 embedding),先做"用户显式 `/add-file`" |
| **Cline** | "大上下文自我意识" — 让 LLM 主动说"我需要 compact" | ✅ 工具结果超阈值时,在工具返回里塞"⚠️ 上下文已用 75%" |
| **Aider** | Repo map: 静态分析生成"项目骨架"塞进 system | ⏸ v1.1 |
| **Continue.dev** | Long-term memory 写 `~/.continue/memory.md` 跨会话 | ✅ 完全照搬,但用 JSON-lines 格式 |
| **Devin** | Planning step: 强制模型先写 `PLAN.md` 再执行 | ⏸ v1.0 通过 `workflow.md` 软引导 |

---

## 2. 目标与非目标

### 2.1 目标 (v1.0 必须达成)

1. **记忆可持久**: 项目级约定(`memory.project.md`)跨 qcli 重启不丢
2. **记忆可分类**: 长期记忆支持 `key` + `tags`,能搜索
3. **子任务隔离**: 子 agent 完成后,主上下文**只**看到"我委派了 X,得到结果 Y"
4. **上下文有预算**: 自动按 token 数(粗算 4 字符/token)压缩,不让窗口爆
5. **压缩可解释**: 压缩后用户能看出"哪段被压缩了" + "压缩前/后 token 数"
6. **手动介入**: `/compact` 命令 + `compact` 工具,用户可强制触发
7. **零外部依赖**: 不引入 sqlite / faiss / pgvector (留作 v1.1)

### 2.2 非目标 (v1.0 不做)

- ❌ 向量检索 / embedding 相似度 (需要 pgvector 或本地 LLM,部署门槛高)
- ❌ 跨项目记忆共享 (P2,需要"用户 vs 项目" 的清晰边界)
- ❌ 上下文自动剪枝 "看 LLM 心情" (不可解释,不可调试)
- ❌ 多人协作记忆同步 (需要 server)
- ❌ 子 agent 异步并发 (v1.0 同步,跟 Claude Code 行为一致;v1.1 再加 fan-out)

---

## 3. 架构总览

```
┌─────────────────────────────────────────────────────────────┐
│                       CLI / TUI (cmd/qcli)                  │
│   start: load config → load long-term memory → start Loop   │
└────────────────────────┬────────────────────────────────────┘
                         │
                         ▼
┌─────────────────────────────────────────────────────────────┐
│              agent.Loop  (parent)                            │
│  ┌────────────────┐  ┌─────────────────┐  ┌──────────────┐ │
│  │ History        │  │ ContextManager  │  │ Memory       │ │
│  │ []llm.Message  │←→│ token budget    │←→│ (working)    │ │
│  │ cap=50 msgs    │  │ auto-compact    │  │              │ │
│  └────────────────┘  │ manual compact  │  └──────────────┘ │
│                      │ prune tool results                  │
│                      └─────────────────┘                    │
│  ┌──────────────────────────────────────────────────────┐  │
│  │ Tools: shell | file | memory | task | compact        │  │
│  └──────────────────────────────────────────────────────┘  │
└────────────────────────┬────────────────────────────────────┘
                         │  spawns (synchronous)
                         ▼
┌─────────────────────────────────────────────────────────────┐
│              agent.SubAgent  (child)                         │
│  ┌────────────────┐  ┌─────────────────┐                    │
│  │ History (iso)  │  │ Memory view     │                    │
│  │ (no parent     │  │ (read-only on   │                    │
│  │  visibility)   │  │  parent's long- │                    │
│  └────────────────┘  │  term; own work- │                    │
│                      │  ing memory)     │                    │
│                      └─────────────────┘                    │
│  Returns: {summary, tool_calls_log, tokens_used}            │
└─────────────────────────────────────────────────────────────┘
                         │  saved to
                         ▼
┌─────────────────────────────────────────────────────────────┐
│  Long-term memory  (filesystem, JSON-lines)                 │
│   ~/.qcli/memory.jsonl      (user-level)                    │
│   .qcli/memory.jsonl        (project-level, overrides)      │
└─────────────────────────────────────────────────────────────┘
```

### 3.1 数据流: 一个典型 v1.0 工作流

```
1. 用户: "把 internal/agent/loop.go 拆成 4 个文件,要求 tabs 缩进"
   │
   ▼
2. Loop.runTurn → LLM 决定调 file.write
   │
   ▼
3. file.write 之前,LLM 先调 memory.recall "tabs_indent"
   │   (long-term memory hit → "用 tabs 缩进,改完跑 go test")
   │
   ▼
4. LLM 写文件 → 工具结果回填到 history
   │
   ▼
5. ContextManager: 当前 ~8K tokens, 阈值 30K,继续
   │
   ▼
6. LLM 决定调 shell "go test ./..."
   │
   ▼
7. 工具结果回填 → 上下文 ~12K,继续
   │
   ▼
8. 任务完成。LLM 调 memory.remember "tabs_indent" → 写入 long-term
```

---

## 4. 模块 1: `internal/memory`

### 4.1 数据模型

```go
// internal/memory/memory.go

// Entry is one remembered fact. We use a key-value + tags + TTL
// structure to balance expressiveness and searchability.
type Entry struct {
    Key     string    `json:"key"`               // "tabs_indent", "go_test_command"
    Value   string    `json:"value"`             // "用 tabs,改完跑 go test ./..."
    Tags    []string  `json:"tags,omitempty"`    // ["style", "convention"]
    Source  string    `json:"source,omitempty"`  // "user", "agent", "tool:<name>"
    Created time.Time `json:"created"`
    Updated time.Time `json:"updated"`
    TTL     time.Duration `json:"-"`              // 0 = forever (not persisted)
}
```

**为什么 key-value + tags 而不是自由文本**:
- 用户能精确 recall 一个 key (LLM 容易: "记住 tabs_indent=用 tabs")
- 搜索用 tag 过滤比 free-text 搜索更可解释
- JSONL 持久化 = 每条一行,append-only,无并发风险

### 4.2 两层记忆

```go
// Working memory: 进程内 map,会话结束即丢
type WorkingMemory struct {
    entries map[string]Entry
    mu      sync.RWMutex
}

// Long-term memory: 启动加载,改动时 append 到文件
type LongTermMemory struct {
    path    string
    entries map[string]Entry
    mu      sync.Mutex
}
```

**加载时机**:
- 启动时: `qcli -chat` 或 TUI 进 repl 时,**同步**加载 `~/.qcli/memory.jsonl` 和 `.qcli/memory.jsonl`(项目覆盖用户)
- 注意: 大文件(>1MB)要 warn,不是 load

**保存时机**:
- `memory.remember` 调用时(立即 append,fsync)
- 进程退出前(drain 任何未保存的变更)
- 不需要定期保存(每条立即落盘,简单)

**冲突解决**:
- 同 key 在用户级和项目级都有 → **项目级赢**
- 不 merge(merge 不可解释)

### 4.3 API

```go
package memory

// Working
func (w *WorkingMemory) Remember(key, value string, tags ...string) error
func (w *WorkingMemory) Recall(key string) (Entry, bool)
func (w *WorkingMemory) Forget(key string) bool
func (w *WorkingMemory) Search(query string, tags ...string) []Entry  // substring + tag AND
func (w *WorkingMemory) List() []Entry

// LongTerm
func (l *LongTermMemory) Load(path string) error
func (l *LongTermMemory) Remember(key, value string, tags ...string) error  // 落盘
func (l *LongTermMemory) Recall(key string) (Entry, bool)
func (l *LongTermMemory) Forget(key string) error  // 删盘+删内存
func (l *LongTermMemory) Search(query string, tags ...string) []Entry
func (l *LongTermMemory) List() []Entry
```

### 4.4 存储格式 (JSON Lines)

```jsonl
{"key":"tabs_indent","value":"用 tabs,改完跑 go test ./...","tags":["style","convention"],"source":"user","created":"2026-06-12T09:00:00Z","updated":"2026-06-12T09:00:00Z"}
{"key":"go_test_command","value":"go test ./... && go vet ./...","tags":["verify"],"source":"user","created":"2026-06-12T09:01:00Z","updated":"2026-06-12T09:01:00Z"}
```

**为什么 JSONL 不是 JSON 数组**:
- append-only,无需读完整文件
- 损坏一行不影响其他行 (load 时 skip malformed + warn)
- 可以 grep / awk / 编辑器手动改

### 4.5 Skill: `memory`

LLM 怎么用记忆?通过一个 skill:

```json
{
  "name": "memory",
  "description": "Store, retrieve, and search long-term facts. Use proactively for user-stated conventions, project-specific settings, and any fact that must survive across turns or sessions.",
  "parameters": {
    "operation": "remember | recall | forget | search | list",
    "key": "string (required for remember/recall/forget)",
    "value": "string (required for remember)",
    "query": "string (required for search)",
    "tags": ["array of strings (optional)"]
  }
}
```

**操作语义**:
- `remember` → 写**两层**(working + long-term,用户级或项目级取决于 cwd)
- `recall` → 先查 working,miss 则查 long-term
- `forget` → 两层都删
- `search` → 在两层中 substring match + tag filter
- `list` → 列出所有 keys(摘要,不返回值,避免撑爆 LLM 上下文)

**为什么 LLM 主动调而不是自动 inject**:
- 自动 inject "项目里所有 memory" 会撑爆上下文
- LLM 按需 recall 是 O(1) 大部分时候,O(关键词) 偶尔
- 鼓励 LLM 主动 remember "用户说的话"(避免痛点 A)

### 4.6 测试

| 测试 | 覆盖 |
|---|---|
| `TestWorking_RememberRecallForget` | 基本 CRUD |
| `TestWorking_Search_ByTag` | tag 过滤 |
| `TestWorking_Search_BySubstring` | 内容搜索 |
| `TestLongTerm_Load_PreservesEntries` | 持久化 roundtrip |
| `TestLongTerm_Load_SkipsMalformedLines` | 一行损坏不影响其他 |
| `TestLongTerm_Remember_AppendsAtomically` | 并发 remember 不交错 |
| `TestLongTerm_Forget_DeletesFromDisk` | 删完 reload 不在 |
| `TestConflict_ProjectOverridesUser` | 同 key 两层都有 → 项目赢 |
| `TestSkill_Memory_AllOperations` | skill.Execute 5 个 op 路径 |
| `TestSkill_Memory_SandboxEnforced` | memory 文件受 .qcli 目录策略 |

(预计 10 用例)

---

## 5. 模块 2: `internal/agent/subagent`

### 5.1 概念模型

```
Parent Loop                         SubAgent
───────────                         ────────
"调研 go.mod 里有哪些 module,
 哪些是公司内部包"          ──task──>   (独立 history)
                                    (独立 maxTurns)
                                    (独立 budget)
                                    (可用 skills: shell, file, memory)
                                          │
                                          ▼
                                     完成任务,生成摘要
                                          │
            "找到 47 个 module,            │
             12 个是公司内:        <─summary─ 
             foo.bar/{a,b,c}..."
```

**关键决策: 同步 vs 异步**

| 决策 | v1.0 选 | 理由 |
|---|---|---|
| 同步 | ✅ | 跟 Claude Code 一致;不引入 goroutine 生命周期管理;LLM 用普通函数调语法 |
| 异步 | ❌ | v1.0 暂不做;v1.1 加 fan-out / 并发调研 |

### 5.2 SubAgent 接口

```go
// internal/agent/subagent.go

type SubAgentConfig struct {
    Name         string   // "researcher" / "coder" / "tester" — 用于日志
    SystemPrompt string   // 子 agent 的 system 消息(可选,空 = 用父的)
    MaxTurns     int      // 子 agent 自己的 maxTurns (默认 5, 防止子 agent 失控)
    MaxTokens    int      // 上下文预算 (默认 20K)
    AllowedSkills []string // 白名单,空 = 全部 (v1.0 暂不限制,留口)
    Depth        int      // 当前嵌套深度,>3 拒绝 (防递归)
}

type SubAgentResult struct {
    Summary    string                // 子 agent 最后一次 assistant 文本
    Turns      int                   // 实际用了几轮
    TokensUsed int                   // 估算
    Trace      []SubAgentTurnTrace   // 调试用,可选
}

type SubAgentTurnTrace struct {
    Role       string
    Content    string
    ToolName   string
    ToolResult string
}

// SpawnSubAgent runs a child agent in isolation.
// It BLOCKS until the child finishes (or maxTurns/maxTokens hits).
// The child does NOT see parent's history. Parent does NOT see child's
// tool calls — only Summary.
func SpawnSubAgent(
    ctx context.Context,
    adapter llm.Adapter,
    parent *Loop,            // for shared Memory + logger + skill registry
    cfg SubAgentConfig,
    task string,
) (SubAgentResult, error)
```

### 5.3 隔离机制

```go
func SpawnSubAgent(ctx, adapter, parent, cfg, task) (SubAgentResult, error) {
    // 1. 独立 history: 父 history 复制? NO. 全新的空 slice.
    //    child.history = []  ← 关键
    //
    // 2. 注入 system prompt
    //    child.systemMessages = [cfg.SystemPrompt or parent.systemMessages]
    //    child.history = [user("task: " + task)]
    //
    // 3. Memory view:
    //    - child 可见 父的 long-term memory (read-only — child 不写盘)
    //    - child 有自己的 working memory (临时)
    //    - child 调的 memory.remember → **只写 working**,不落盘
    //    - 原因: child 写盘污染父的项目记忆
    //
    // 4. Context budget: child 用自己的 ctx,自己的 compact 策略
    //
    // 5. Tool calls: child 的工具调用**不**回填到父 history
    //    父 history 收到一条 assistant 消息:
    //      "[SubAgent 'researcher' returned]\n{summary}"
    //
    // 6. 深度限制: cfg.Depth > 3 → 拒绝并返回 error
    //
    // 7. 取消: 父 ctx 取消 → 子 ctx 也取消 (withCancel 链)
}
```

### 5.4 Skill: `task`

LLM 通过 `task` skill 调度子 agent:

```json
{
  "name": "task",
  "description": "Delegate a self-contained task to an isolated sub-agent. The sub-agent has its own context and will not pollute the conversation history. Use for: codebase exploration, focused research, multi-step verification. Returns a concise summary.",
  "parameters": {
    "agent": "string (e.g. 'researcher', 'coder'; future: registry of presets)",
    "prompt": "string (the task description; sub-agent starts cold with this)",
    "max_turns": "int (optional, default 5)"
  }
}
```

**LLM 行为契约** (写在 workflow.md 里):
- 任务**可一句话描述** → 不需要 sub-agent
- 任务**需要 3+ 工具调用** → 用 sub-agent
- 任务**结果用户不关心过程** → 用 sub-agent(典型: "列所有 TODO 注释")
- 任务**需要用户中途决策** → 不要用 sub-agent

### 5.5 SubAgent Profile (预设, v1.0 内置 2 个)

```yaml
# config.yaml (新增)
subagents:
  presets:
    researcher:
      system_prompt: |
        You are a research sub-agent. Your job is to answer a specific
        question with minimal side effects. Use shell/file tools to gather
        information, but do NOT modify any files. Return a concise summary
        (1-3 paragraphs) with file paths and line numbers.
      max_turns: 5
      max_tokens: 20000
    coder:
      system_prompt: |
        You are a coding sub-agent. Complete a focused implementation
        task. Use file/shell tools to read and edit. After completion,
        return a summary of what changed and any verification done.
      max_turns: 8
      max_tokens: 30000
```

**为什么 v1.0 不做 plugin 系统**:
- 2 个预设覆盖 80% 场景
- 用户可手写配置加更多
- v1.1 再做"自动 sub-agent"(LLM 自己选 profile)

### 5.6 测试

| 测试 | 覆盖 |
|---|---|
| `TestSubAgent_IndependentHistory` | 子 history 改了不影响父 |
| `TestSubAgent_ParentDoesNotSeeChildToolCalls` | 父 history 只有 summary |
| `TestSubAgent_MemoryReadOnly` | 子 memory.remember 不落盘 |
| `TestSubAgent_ResultIncludesSummary` | 摘要可读 |
| `TestSubAgent_DepthLimit` | 嵌套第 4 层拒绝 |
| `TestSubAgent_MaxTurnsEnforced` | 子不会无限跑 |
| `TestSubAgent_ContextCancel_Propagates` | 父取消 → 子退出 |
| `TestSubAgent_NoParentMemoryLeak` | 父 working memory 干净 |
| `TestSkill_Task_BasicInvocation` | skill.Execute "task" 路径 |
| `TestSkill_Task_PassesPromptToChild` | 参数传递正确 |

(预计 10 用例)

---

## 6. 模块 3: `internal/context` (ContextManager)

### 6.1 责任

回答 4 个问题:
1. **当前用了多少 token?** (估算)
2. **还剩多少 token?** (相对于模型的窗口)
3. **要不要压缩?** (auto-compact 策略)
4. **压缩什么?** (选哪段历史)

### 6.2 Token 估算

```go
// Estimate: 4 chars per token (英文), 1.5 chars per token (中文)
// 经验值,误差 ±20% — 够了,因为窗口有 30% 余量
func EstimateTokens(messages []llm.Message) int {
    total := 0
    for _, m := range messages {
        // tool_calls 也占 token
        n := len(m.Content)
        for _, tc := range m.ToolCalls {
            n += len(tc.Function.Name) + len(tc.Function.Arguments)
        }
        // 中英文混排: 数 rune 而不是 byte
        if isMostlyCJK(m.Content) {
            total += n * 2 / 3  // CJK 字符 token 化更密
        } else {
            total += n / 4
        }
    }
    return total
}
```

**为什么不调 tiktoken**:
- 引入 CGO 或 wasm 部署门槛高
- v1.0 用粗估 + 30% buffer 足够
- 切窗口触发后再用真实 tokenizer 校准 (v1.1)

### 6.3 自动压缩策略

```go
// internal/context/manager.go

type Policy struct {
    MaxTokens           int     // 模型窗口 (默认 30000,留 buffer)
    CompactThreshold    float64 // 触发压缩的比例,默认 0.75
    KeepRecentMessages  int     // 压缩后保留最近 N 条不压缩,默认 6
    ToolResultKeepChars int     // 工具结果裁剪后保留字符数,默认 500
}

type Manager struct {
    messages []llm.Message
    policy   Policy
}

// MaybeCompact 在每轮 LLM 调用前触发
// 返回 (newMessages, wasCompacted, err)
func (m *Manager) MaybeCompact(
    ctx context.Context,
    summarizer Summarizer,    // 一个 LLM 调用接口
) ([]llm.Message, bool, error)
```

**算法**:
```
1. tokens = EstimateTokens(messages)
2. if tokens < MaxTokens * CompactThreshold: return unchanged
3. boundary = KeepRecentMessages  // 最后 N 条不碰
4. toCompact = messages[:len-boundary]
5. if len(toCompact) < 4: return unchanged  // 太少不值得
6. summary := call LLM("用 ≤ 200 字总结以下对话,保留决定/约束/重要事实:\n" + render(toCompact))
7. newMessages = [
       system("## Earlier context (summarized at <ts>)\n" + summary),
       ...messages[boundary:],
   ]
8. tokens2 = EstimateTokens(newMessages)
9. if tokens2 >= tokens: return unchanged  // 压缩失败,放弃
10. log: "compacted: 12.4K → 3.1K tokens, 7 messages → 1 summary"
11. return newMessages, true, nil
```

### 6.4 工具结果剪枝 (单独策略)

工具结果经常是 huge (cat 一个 5K 行的文件 = ~20K tokens)。
剪枝**不**需要 LLM 调用,**总是**做,比压缩便宜。

```go
// PruneToolResults 把超出 keepChars 的工具结果截断,保留头尾
func PruneToolResults(messages []llm.Message, keepChars int) []llm.Message {
    for i, m := range messages {
        if m.Role == "tool" && len(m.Content) > keepChars*2 {
            // 保留前 1/3 + 后 2/3 (因为后文往往有 LLM 关心的 "结果")
            head := m.Content[:keepChars]
            tail := m.Content[len(m.Content)-keepChars*2:]
            messages[i].Content = head + "\n\n[... truncated " +
                strconv.Itoa(len(m.Content) - keepChars*3) + " chars ...]\n\n" + tail
        }
    }
    return messages
}
```

**不**剪 system/assistant/user 消息(都是人写的,不能裁)。

### 6.5 Skill: `compact`

LLM 可以**显式**触发压缩(自动策略没触发时,LLM 觉得上下文变杂了):

```json
{
  "name": "compact",
  "description": "Manually compact the conversation history. Use when you feel the context is becoming noisy or unfocused, or when the user asks you to 'compress' or 'summarize'.",
  "parameters": {
    "scope": "all | recent | tool_results (default: all)",
    "keep_recent": "int (default 6)"
  }
}
```

- `all` → 调 `MaybeCompact` (走 LLM 摘要)
- `recent` → 调 `MaybeCompact` 但 keep_recent=N
- `tool_results` → 只跑 `PruneToolResults`,不调 LLM

### 6.6 用户命令: `/compact`

TUI 模式直接接受 `/compact`:

```
[User] /compact
[INFO ] compacting context: 18.4K tokens, 14 messages
[INFO ] compacted: 18.4K → 4.2K tokens (77% reduction)
[User] /compact tool_results
[INFO ] pruned 3 tool results, 12.1K → 3.8K chars
```

### 6.7 测试

| 测试 | 覆盖 |
|---|---|
| `TestEstimateTokens_BasicEnglish` | 英文 4 字符/token |
| `TestEstimateTokens_CJKRune` | 中文 rune count |
| `TestManager_UnderThreshold_NoCompact` | 低于 75% 不动 |
| `TestManager_OverThreshold_Compacts` | 触发压缩 + LLM 摘要 |
| `TestManager_Compact_KeepsRecentN` | 最后 6 条保留 |
| `TestManager_Compact_FailurePreservesOriginal` | 压缩后没变小 → 放弃 |
| `TestPruneToolResults_TruncatesHeadTail` | 保留前 1/3 + 后 2/3 |
| `TestPruneToolResults_LeavesShortIntact` | 短结果不动 |
| `TestPruneToolResults_SkipsNonToolMessages` | 不动 assistant/user |
| `TestSkill_Compact_AllScope` | 走 LLM 摘要路径 |
| `TestSkill_Compact_ToolResultsScope` | 走 prune 路径 |

(预计 11 用例)

---

## 7. 集成: Loop + 新工具

### 7.1 Loop 改造

```go
type Loop struct {
    // ... 现有字段 ...
    memory       *memory.WorkingMemory   // 新增:per-session
    longterm     *memory.LongTermMemory  // 新增:跨 session
    ctxMgr       *context.Manager        // 新增:上下文预算
    parentDepth  int                     // 新增:0 = 顶层,>0 = subagent
}

func (l *Loop) SetMemory(w *memory.WorkingMemory, lt *memory.LongTermMemory) { ... }
func (l *Loop) SetContextPolicy(p context.Policy) { ... }
```

**`buildMessages()` 改造** (关键):

```go
func (l *Loop) buildMessages() []llm.Message {
    // 1. 拼 system + history
    msgs := append(system..., history...)
    // 2. ContextManager 预处理 (prune + maybe compact)
    msgs, _, err := l.ctxMgr.PrepareForCall(msgs, l.summarizer)
    // 3. 错误不能 fatal — log warn,继续用原始 msgs
    return msgs
}
```

**`runTurn()` 改造**: 在每次 LLM 调用前自动跑 `ctxMgr.PrepareForCall`,不加额外代码。

### 7.2 Skill 注册

```go
// internal/cli/root.go
func registerBuiltInSkills(loop *agent.Loop) {
    skill.Register(memory.NewSkill(loop.Memory(), loop.LongTerm()))
    skill.Register(subagent.NewTaskSkill(loop))  // 名字 "task"
    skill.Register(context.NewCompactSkill(loop))
    // ... 已有 shell, file ...
}
```

### 7.3 配置示例

```yaml
# config.yaml (v1.0)
provider: openai
api_key: sk-...
model: claude-3-5-sonnet

# 新增
memory:
  user_path: ~/.qcli/memory.jsonl
  project_path: .qcli/memory.jsonl
  auto_load: true
  auto_save: true

context:
  max_tokens: 30000
  compact_threshold: 0.75
  keep_recent_messages: 6
  tool_result_keep_chars: 500

subagents:
  enabled: true
  max_depth: 3
  presets:
    researcher: {max_turns: 5, max_tokens: 20000, ...}
    coder: {max_turns: 8, max_tokens: 30000, ...}
```

### 7.4 启动顺序

```
1. 解析 CLI flags + env + config
2. logger init
3. adapter build
4. sandbox install
5. memory load  ← 新: 加载 long-term,失败不 fatal
6. context manager init  ← 新
7. loop create
8. 装 loop memory + long-term  ← 新
9. register built-in skills (含新 3 个)
10. run TUI / -chat
11. shutdown: memory flush
```

---

## 8. 测试策略

### 8.1 单测 (新代码自带)

3 个新包合计 31 用例 (见 4.6 / 5.6 / 6.7)。

### 8.2 集成测试 (端到端契约)

新增 `internal/agent/integration_test.go` (5 用例):

| 测试 | 覆盖 |
|---|---|
| `TestEnd2End_MemoryPersistsAcrossRuns` | 第一次 remember, 第二次加载,recall 命中 |
| `TestEnd2End_SubAgentIsolatesContext` | 父 history 不被子的工具调用污染 |
| `TestEnd2End_ContextCompactionTriggersAuto` | 假装 100+ 轮, 验证自动压缩 |
| `TestEnd2End_LongSession_StaysUnderBudget` | 50 轮跑完, token 始终 < 阈值 |
| `TestEnd2End_CompactSkill_Path` | LLM 调 compact 工具, 上下文真的变短 |

### 8.3 手工 smoke

```bash
# Test 1: memory 跨重启
$ ./qcli.exe -chat "remember that this project uses tabs"
[INFO ] memory.remember tabs_indent="用 tabs,改完跑 go test ./..."
$ cat .qcli/memory.jsonl
{"key":"tabs_indent","value":"用 tabs,改完跑 go test ./...",...}
$ ./qcli.exe -chat "what's the indent style?"
[LLM 调 memory.recall → "用 tabs,改完跑 go test ./..."]

# Test 2: sub-agent 隔离
$ ./qcli.exe -chat "用 task 工具调研 go.mod 里的公司内部包"
[INFO ] SUBAGENT 'researcher' started, depth=1
[INFO ] SUBAGENT 'researcher' finished, 4 turns, 2.3K tokens
[LLM 用一条 assistant 消息总结,父 history 没被污染]

# Test 3: 自动 compact
$ ./qcli.exe -chat "用 compact 工具看看上下文"
[INFO ] context before: 8.4K tokens, 12 messages
[INFO ] context after:  2.1K tokens, 7 messages (1 summary)
```

---

## 9. 实施路线 (3 个 PR)

### PR 1 (v1.0-alpha, 1 周): `internal/memory` + memory skill

- 8-10 用例
- 用户**立即**能感知的价值:约定不丢
- 零侵入,Loop 不动,只新增 skill
- 风险低

### PR 2 (v1.0-beta, 1 周): `internal/agent/subagent` + task skill

- 10 用例
- 长调研任务场景**明显**改善
- 中等侵入 (Loop 加 parentDepth)
- 风险中(子 agent 资源占用)

### PR 3 (v1.0-rc, 1 周): `internal/context` + compact skill + 集成

- 11+5 = 16 用例
- 长会话不爆
- 较大侵入 (Loop.buildMessages 改)
- 风险中(压缩策略可能误删重要上下文)

### 验收

- `go test ./...` 全过(预计 79 + 31 + 5 = **115+** 用例)
- 3 个 smoke 测试通过
- PROGRESS.md 更新到 v1.0
- README.md + readme_cn.md 加新章节

---

## 10. 风险与缓解

| 风险 | 影响 | 缓解 |
|---|---|---|
| **压缩误删重要上下文** | 高 — LLM 丢失关键决策 | 1. 保留最后 6 条不压缩 2. 摘要 prompt 强调"保留决定/约束/事实" 3. 压缩前 log warning 4. 提供 `/undo-compact` (v1.1) |
| **子 agent 资源耗尽** | 中 — 进程 OOM | max_turns + max_tokens 双重限制 |
| **子 agent 嵌套失控** | 中 — 死循环 | depth > 3 拒绝 |
| **memory 文件损坏** | 中 — 启动失败 | load 时 skip malformed + warn, 不 fatal |
| **估算 token 不准** | 低 — 压缩过早/过晚 | 30% buffer 兜底;v1.1 接 tiktoken |
| **写入长期记忆的 key 冲突** | 低 — 项目覆盖用户是预期行为 | 在 CLI log 显示来源 |
| **memory.remember 撑爆 LLM 上下文** | 低 — LLM 不会主动 spam | working memory 不在 LLM payload 里(只在工具调用时查询) |

---

## 11. 开放问题 (评审时讨论)

1. **子 agent 完成后,要不要把 tool_calls 摘要回填到父 history?**
   - 选项 A: 不回填(只 summary) — 干净,但父可能想"verify"
   - 选项 B: 摘要工具调用名(无参数/结果) — 给父审计能力
   - **倾向 A**,验证由子自己完成,父信子

2. **memory 是不是应该支持 TTL (自动过期)?**
   - "本次会话的临时约定" 用 working
   - "项目约定" 不需要 TTL
   - **倾向 v1.0 不做 TTL**, working 已是 ephemeral, long-term 永久

3. **compress 后是否给 LLM 一个 "压缩后注入" 的 system 消息,告知它"以下是你之前对话的摘要,不要假装你记得细节"?**
   - **倾向是** — 减少 LLM 幻觉
   - 加在 summary 末尾:"[注: 上述是早期对话的摘要;不要在后续回答中编造细节,如需查证请调 memory.recall]"

4. **sub-agent 是否能用 sub-agent (递归)?**
   - **是,但限深 3**
   - 例子: 父→researcher(列公司内部包)→coder(为其中一个包写单测) = depth 2

5. **要不要支持 `/memory show` 把当前 long-term 内容打印出来?**
   - **v1.0 不做**(用户能直接 cat .qcli/memory.jsonl)
   - v1.1 加 `qcli memory list` 子命令

6. **多用户共用项目时,project memory 怎么协同?**
   - 暂不解决 (P2)
   - v1.0: 写 .qcli/memory.jsonl 到 .gitignore,每个开发者独立
   - 替代方案: 提供 `qcli memory sync` 命令 (v1.1,需 git LFS 或类似)

---

## 12. 总结

v1.0 把 qcli 从 "能聊天的 AI CLI" 升级为 **"有记忆、会分身的 AI CLI"**:

- **Memory** 让"用户说过的话"活过上下文窗口、活过进程退出
- **SubAgent** 让"长任务不污染主对话"成为默认行为
- **ContextManager** 让"长会话不爆"是自动的,不是用户操心的事

3 个 PR 累计 ~1 周,新增 ~115 用例,核心包覆盖率维持 80%+。

---

*等待用户评审。确认后: 创建 3 个 task (PR1/PR2/PR3) 进入 Plan 模式,按 PR1 → PR2 → PR3 顺序实施。*
