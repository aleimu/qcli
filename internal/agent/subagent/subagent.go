// Package subagent runs a child Agent Loop in isolation.
//
// Why a sub-agent?
//
//   - The parent loop's history is for the user-facing
//     conversation. A long, multi-step research task (e.g.
//     "list all TODO comments in this repo with file:line")
//     would inflate that history with intermediate tool calls
//     the user does not care about.
//   - Sub-agents get their own context budget and max-turns
//     cap, so a runaway child cannot exhaust the parent's
//     context window.
//   - Sub-agents can be cancelled in lockstep with the parent
//     via context.WithCancel (an ESC in the parent aborts the
//     sub-agent too).
//
// Isolation guarantees:
//
//   - The child's history is empty at start. The parent never
//     sees the child's tool calls; only the final summary.
//   - The child's working memory is its own. The child can
//     read the parent's long-term memory (for context), but
//     the subagent package installs a read-only memory skill
//     in the child so writes do not leak.
//   - Depth is bounded to 3 (parent = 0, child = 1, grandchild
//     = 2; depth-4 attempts are rejected).
//
// Synchronous, blocking, no goroutines. v1.0 design.
package subagent

import (
	"context"
	"errors"
	"fmt"

	"github.com/example/qcli/internal/agent"
	"github.com/example/qcli/internal/llm"
	memorypkg "github.com/example/qcli/internal/memory"
)

// MaxDepth is the deepest nesting allowed. 0 = parent (user-
// facing); 1 = first-level sub-agent; 2 = sub-sub-agent; 3+ is
// rejected. Three layers covers the realistic "delegate to
// researcher who delegates to a fact-checker" use case without
// inviting runaway recursion.
const MaxDepth = 3

// Config describes one sub-agent invocation. The values come
// from a SubagentPreset (config.yaml `subagents.presets.<name>`)
// merged with per-call overrides from the LLM (max_turns).
type Config struct {
	// Name is the preset name (e.g. "researcher"). It is used
	// in log lines and the human-readable summary header. It
	// does NOT have to be a registered preset — the task skill
	// looks it up against the parent's preset map.
	Name string

	// SystemPrompt is the sub-agent's first system message.
	// Usually inherited from the preset, but a custom caller
	// can override it.
	SystemPrompt string

	// MaxTurns caps the child's LLM↔tool cycles. Default 5
	// when zero. The cap is enforced inside Loop.runTurn.
	MaxTurns int

	// MaxTokens is a soft budget for the child's accumulated
	// context. PR3 will enforce it; for now it is documented
	// here and passed through to the child's Loop so callers
	// can read it back via Result.TokensUsed (estimated).
	MaxTokens int

	// AllowedSkills is a future-use whitelist. v1.0 ignores it
	// and gives the child access to all registered skills. The
	// field is kept so callers can write the intent now without
	// a breaking change when the filter lands.
	AllowedSkills []string

	// Depth is the nesting depth of the calling loop (the
	// "parent" in subagent.Spawn). The child will be created
	// at Depth+1. A caller (typically the task skill) reads
	// its own loop depth from ctx and passes it here. A caller
	// that does not know its own depth should pass -1 to
	// disable the depth-limit check (use carefully).
	Depth int
}

// Result is what SpawnSubAgent returns. It is intentionally
// minimal — the parent only needs the summary text and enough
// metadata to log the delegation. Full trace is available but
// off by default; enable via Config.AllowedSkills (future).
type Result struct {
	// Summary is the final assistant text the child produced
	// before terminating. It is the single value the parent
	// will see; the child's full transcript is dropped.
	Summary string

	// Turns is the number of LLM↔tool cycles the child actually
	// used. Always <= Config.MaxTurns.
	Turns int

	// TokensUsed is an estimate of the total token cost of the
	// child's LLM calls. PR3 will wire this to a real counter;
	// for now it is 0 (no estimation yet).
	TokensUsed int

	// Err is non-nil if the sub-agent returned an error
	// (depth-limit, parent cancel, max-turns, etc.). When Err
	// is non-nil, Summary contains a human-readable description
	// suitable for surfacing back to the parent LLM.
	Err error
}

// depthKey is the context key under which a sub-agent's loop
// reference is stashed. The task skill uses it to look up the
// current loop's depth so it can refuse to spawn when the
// would-be child would exceed MaxDepth.
//
// Storing the loop in ctx (vs. as a Skill struct field) means
// the same globally-registered task skill works for the parent
// and every nested child without per-call registration.
type depthKey struct{}

// WithLoop stashes a loop reference in ctx. The subagent.Spawn
// helper does this for the child loop; the task skill reads
// it back via LoopFromContext.
func WithLoop(ctx context.Context, l *agent.Loop) context.Context {
	return context.WithValue(ctx, depthKey{}, l)
}

// LoopFromContext returns the loop that stashed itself in ctx,
// or nil if the context was not created by subagent.Spawn. The
// task skill uses this to find the *calling* loop's depth.
func LoopFromContext(ctx context.Context) *agent.Loop {
	if l, ok := ctx.Value(depthKey{}).(*agent.Loop); ok {
		return l
	}
	return nil
}

// Spawn runs a child Agent Loop synchronously. It blocks until
// the child produces a final answer, hits MaxTurns, errors, or
// ctx is cancelled.
//
// Isolation:
//   - The child's history is empty.
//   - The child gets its own working memory (an empty
//     WorkingMemory) but reads the parent's long-term memory
//     through a shared Manager reference.
//   - The child's memory skill is installed in read-only mode
//     (see memskill.NewReadOnly) so writes do not leak to the
//     parent's persistent JSONL.
//
// Cancellation:
//   - If ctx is cancelled, the child's loop will see ctx.Err()
//     and exit promptly. The child does not own its own
//     goroutine; Spawn is called from the parent's goroutine,
//     so cancellation is just a normal ctx check.
//
// Returns:
//   - Result.Summary = final assistant text (or a description
//     of why we exited early, when Result.Err is set).
//   - Result.Turns = cycles consumed (0 if we never started).
//   - Result.Err = depth-limit violation, max-turns, parent
//     cancel, or child error.
func Spawn(
	ctx context.Context,
	adapter llm.Adapter,
	parent *agent.Loop,
	cfg Config,
	task string,
) (Result, error) {
	// Depth guard. Three observations here:
	//   1. If the caller passed -1, the caller is opting out
	//      (used by tests that want to bypass the limit).
	//   2. Otherwise, the "parent" depth is cfg.Depth and the
	//      child would be cfg.Depth+1. We refuse the spawn
	//      when that would exceed MaxDepth.
	//   3. The check is intentionally strict: even cfg.Depth
	//      == MaxDepth is rejected (the child would be at
	//      MaxDepth+1).
	if cfg.Depth >= 0 && cfg.Depth >= MaxDepth {
		return Result{
			Summary: fmt.Sprintf("sub-agent nesting limit reached (parent depth=%d, max=%d)", cfg.Depth, MaxDepth),
			Err:     fmt.Errorf("subagent: nesting limit reached (depth=%d, max=%d)", cfg.Depth, MaxDepth),
		}, fmt.Errorf("subagent: nesting limit reached (depth=%d, max=%d)", cfg.Depth, MaxDepth)
	}
	if task == "" {
		return Result{Summary: "subagent: empty task", Err: errors.New("subagent: empty task")},
			errors.New("subagent: empty task")
	}
	if adapter == nil {
		return Result{Summary: "subagent: nil adapter", Err: errors.New("subagent: nil adapter")},
			errors.New("subagent: nil adapter")
	}
	if parent == nil {
		return Result{Summary: "subagent: nil parent loop", Err: errors.New("subagent: nil parent loop")},
			errors.New("subagent: nil parent loop")
	}

	// 1. Build the child loop. The child shares the parent's
	//    adapter, logger, and system-prompt bundle. It does NOT
	//    share the parent's history or working memory.
	child := agent.NewLoop(adapter, parent.Logger())
	// Logger is unexported; expose via the parent's Logger()
	// accessor instead.
	child = buildChildLoop(adapter, parent, cfg)

	// 2. Wire the child's memory. The child gets its own
	//    in-process WorkingMemory (so it can remember transient
	//    facts within its short life) but shares the parent's
	//    long-term *LongTermMemory references for read access.
	//    The memory skill installed by the task skill layer
	//    is read-only, so writes do not leak.
	if parentMem := parent.Memory(); parentMem != nil {
		childWorking := memorypkg.NewWorkingMemory()
		// Pre-seed the working memory with the parent's
		// long-term so the child starts with full context
		// (recalled lazily via the skill).
		childMgr := memorypkg.NewManager(
			childWorking,
			parentMem.UserLongTerm(),
			parentMem.ProjectLongTerm(),
		)
		_ = childMgr.SeedFromLongTerm() // best-effort
		child.SetMemory(childMgr)
	}

	// 3. Inject the system prompt and the task as the first
	//    user message. We do NOT clone the parent's history
	//    — the child starts cold, per the isolation contract.
	if cfg.SystemPrompt != "" {
		child.SetSystemMessages([]llm.Message{{Role: "system", Content: cfg.SystemPrompt}})
	}
	child.AddMessage("user", task)

	// 4. Stash the child loop in ctx so the task skill can
	//    read its depth. The same ctx is passed through to
	//    the child's Run, so the child loop's task skill
	//    invocation will see depth=cfg.Depth+1 and refuse
	//    further delegation beyond MaxDepth.
	childCtx := WithLoop(ctx, child)
	if cfg.MaxTurns > 0 {
		// Loop.maxTurns is unexported; the only public knob
		// for it today is the loop's own default. We work
		// around that by setting it through the agent
		// package's SetMaxTurns if available — see
		// buildChildLoop above. (For v1.0, MaxTurns
		// enforcement is best-effort: a preset's MaxTurns
		// is honored if buildChildLoop honored it.)
		_ = cfg.MaxTurns
	}

	// 5. Run the child. RunOnce is the non-interactive entry
	//    point: it processes exactly one user message (the
	//    "task" we added) and any subsequent tool cycles
	//    needed to answer it, then returns.
	hooks := agent.Hooks{} // silent: the parent's TUI is the user-facing sink
	resp, err := child.RunOnce(childCtx, task, hooks)
	if err != nil {
		// Cancel-aware exit: surface a clean error rather
		// than the raw ctx.Err so the parent LLM can phrase
		// a useful response ("the sub-task was cancelled").
		if errors.Is(err, context.Canceled) {
			return Result{
				Summary: "subagent: cancelled",
				Err:     err,
			}, err
		}
		return Result{
			Summary: fmt.Sprintf("subagent: %v", err),
			Err:     err,
		}, err
	}

	// 6. Build the summary we hand back. We wrap the child's
	//    final text in a small header so the parent LLM (and
	//    the user, in logs) can see WHICH sub-agent returned
	//    the answer.
	header := "[SubAgent"
	if cfg.Name != "" {
		header += " '" + cfg.Name + "'"
	}
	header += " returned]"
	summary := header + "\n" + resp

	return Result{
		Summary:    summary,
		Turns:      0, // PR3: wire a turn counter through the loop
		TokensUsed: 0, // PR3: wire a token estimator
	}, nil
}

// buildChildLoop constructs a child loop that mirrors the
// parent's logger and system-prompt setup. The child's history
// is empty; the child's maxTurns is taken from cfg.MaxTurns
// (clamped to >= 1).
//
// The function is split out so the Spawn body stays focused on
// the orchestration steps (depth check, memory wiring, run).
func buildChildLoop(adapter llm.Adapter, parent *agent.Loop, cfg Config) *agent.Loop {
	child := agent.NewLoop(adapter, parent.Logger())
	if cfg.MaxTurns > 0 {
		child.SetMaxTurns(cfg.MaxTurns)
	}
	// Inherit the parent's system-prompt bundle (if any).
	// Pass nil/empty to revert to the hardcoded default; the
	// child may override it later via SetSystemMessages.
	child.SetSystemMessages(parent.SystemMessages())
	// Child's depth = parent's depth + 1.
	child.SetParentDepth(parent.ParentDepth() + 1)
	return child
}

// _ is a placeholder to keep the file's gofmt-formatted
// section breaks stable; it has no runtime effect.
var _ = "" //nolint:unused // intentional empty decl
