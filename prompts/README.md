# qcli prompts

This directory holds the prompt fragments injected into the LLM as
system messages. **All prompt text is loaded from files at startup,**
so you can change qcli's behavior without recompiling.

## Files

| File | Purpose | Default loaded as |
|------|---------|-------------------|
| `system.md`    | Identity, environment, available skills | one `system` message |
| `style.md`     | Output style rules (the 6 principles)   | one `system` message |
| `workflow.md`  | To-do / multi-step task guidance        | one `system` message |

Each file is sent to the model as a **separate** `system` role message.
The model sees them in lexicographic order: `style.md` → `system.md`
→ `workflow.md`. (We name them this way only because the user reads
them in that order in this README; the LLM receives them in
`system → style → workflow` order at runtime.)

## How to customize

1. Edit any `.md` file in this directory directly.
2. Restart qcli — the loader reads files once per process.
3. To make a **project-specific** override, point `config.yaml` at a
   different `prompts.dir`:

   ```yaml
   prompts:
     dir: ./prompts/myproject
   ```

4. Missing files are OK: the loader falls back to built-in defaults
   embedded in the binary, so deleting a file restores v0.5 behavior.

## Why this exists

Hardcoding prompts in Go source means every behavior tweak is a code
change. Loading from files means a user can:

- Switch qcli from "terse" to "verbose" by editing `style.md`.
- Inject project-specific guidance in `workflow.md` (e.g. "always
  run `go test ./...` after editing Go files").
- A/B test different prompts without rebuilding.

See `doc/DESIGN.md` and `doc/PROGRESS.md` for the rationale.
