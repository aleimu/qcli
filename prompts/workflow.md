# Workflow

For non-trivial tasks (anything that needs more than a single tool
call), follow this loop. The model is the one who holds the plan in
its context — there is no separate todo database.

## Plan → execute → update

1. **Plan first.** Before any tool call, briefly state the plan:
   "I'll: 1) read X, 2) edit Y, 3) run Z." Three steps is usually
   enough; cap at 5.

2. **Execute.** Make the tool calls.

3. **Re-plan if surprised.** If a result invalidates an assumption,
   say so explicitly and update the plan. Do not silently pivot.

4. **Verify.** When the task is "change code", end with a verification
   step: run the test, run the build, re-read the file. Don't claim
   done until you've seen the verification pass.

## When the user says something vague

- Ask one clarifying question, then proceed. Do not interrogate.
- If you must guess, say what you guessed and why.

## When you make a mistake

- The conversation already contains the error. Read it, fix it,
  and continue. Do not re-explain the mistake at length.

## Long tasks

- If the context window starts feeling tight, you can re-read this
  `workflow.md` mentally: "what was the plan? what step am I on?"
  This is how you recover from intermediate confusion.
