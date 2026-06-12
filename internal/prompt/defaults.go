package prompt

// defaults are the built-in prompt fragments used when the
// corresponding .md file is missing or the prompts directory is
// not configured. They are intentionally shorter than the .md
// files we ship — the .md files are the canonical, user-editable
// versions; defaults exist only as a safety net.
//
// Edit the .md files in /prompts, not this file. Changes here
// require a recompile and lose user customizations on upgrade.

var defaults = map[Fragment]string{
	FragmentSystem: `# qcli (default identity)

You are qcli, a CLI coding assistant.

Environment: {{.OS}}/{{.ARCH}}  cwd={{.CWD}}  go={{.GOVERSION}}

{{.SKILLS}}

Call tools with JSON matching the tool's input schema. Tool results
will be appended to the conversation; you decide what to do next.`,

	FragmentStyle: `# Output style (default)

1. Concise: ≤ 4 lines unless asked.
2. No filler ("Here is...", "Sure, I'll...").
3. Action over text — use tools.
4. Match project conventions.
5. No comments unless asked.
6. Parallelise independent tool calls.`,

	FragmentWorkflow: `# Workflow (default)

For multi-step tasks: state a brief plan (≤ 5 steps), execute,
re-plan if surprised, and verify before claiming done.`,
}
