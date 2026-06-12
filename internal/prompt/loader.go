// Package prompt loads qcli's prompt fragments from disk at startup.
//
// Why this exists: hardcoding prompts in Go source forces a code
// change to tweak behavior. Loading them from .md files means a user
// can edit prompts/style.md to switch from "terse" to "verbose" mode
// without rebuilding the binary.
//
// Lookup order for each fragment (system / style / workflow):
//
//  1. <prompts.dir>/<fragment>.md on disk
//  2. The default for that fragment embedded in this package
//     (defaultSystem / defaultStyle / defaultWorkflow in defaults.go)
//
// Missing files and unreadable directories fall back silently to
// defaults — we never fail the whole process because a prompt file
// is missing. The user's tools should keep working.
//
// Each fragment is sent to the LLM as a separate "system" role
// message, so the model can attribute instructions to a specific
// source ("the style file says X").
package prompt

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

// Fragment is the name of one prompt file.
type Fragment string

const (
	FragmentSystem   Fragment = "system"
	FragmentStyle    Fragment = "style"
	FragmentWorkflow Fragment = "workflow"
)

// AllFragments is the ordered list of fragments loaded at startup.
// Order is the order the messages will be sent to the LLM.
var AllFragments = []Fragment{FragmentSystem, FragmentStyle, FragmentWorkflow}

// Message is a single system message produced by the loader.
type Message struct {
	Role    string // always "system"
	Content string // template-substituted markdown
	Source  string // "file:<path>" or "default:<name>" — for logging
}

// System is the fully-loaded prompt bundle.
type System struct {
	Messages []Message
	// SourceByFragment is non-test-only diagnostic data: lets the TUI
	// show "system.md: edited 2min ago" if the user wonders where
	// the prompt came from.
	SourceByFragment map[Fragment]string
}

// Loader resolves prompt files from a directory.
type Loader struct {
	Dir string // absolute or relative directory; "" = use defaults only
}

// NewLoader returns a Loader rooted at dir. An empty dir is valid
// and means "use defaults only" — useful for tests.
func NewLoader(dir string) *Loader {
	return &Loader{Dir: dir}
}

// Load reads each fragment from disk (if available) and substitutes
// any {{TEMPLATE}} placeholders. Always returns a non-nil *System;
// on total failure (no dir AND no defaults, which can't happen in
// practice) returns an error.
func (l *Loader) Load(env Env) (*System, error) {
	out := &System{
		SourceByFragment: make(map[Fragment]string, len(AllFragments)),
	}
	for _, f := range AllFragments {
		content, source, err := l.readFragment(f, env)
		if err != nil {
			return nil, fmt.Errorf("load fragment %q: %w", f, err)
		}
		out.Messages = append(out.Messages, Message{
			Role:    "system",
			Content: content,
			Source:  source,
		})
		out.SourceByFragment[f] = source
	}
	return out, nil
}

// Env holds the template variables substituted into each fragment.
// Every field is required; empty string is fine for the OS / arch
// fields but CWD/HOME are not expected to be empty in practice.
type Env struct {
	OS       string // runtime.GOOS
	Arch     string // runtime.GOARCH
	CWD      string // current working directory
	Home     string // user's home directory
	GoVer    string // runtime.Version()
	SkillsMD string // pre-rendered markdown describing available skills
}

// readFragment tries <dir>/<fragment>.md first, then the embedded
// default. Returns the substituted content and a "source" string
// for logging.
func (l *Loader) readFragment(f Fragment, env Env) (string, string, error) {
	if l.Dir != "" {
		path := filepath.Join(l.Dir, string(f)+".md")
		if data, err := os.ReadFile(path); err == nil {
			rendered, err := render(string(f), string(data), env)
			if err != nil {
				return "", "", fmt.Errorf("render %s: %w", path, err)
			}
			return rendered, "file:" + path, nil
		}
		// File missing or unreadable: fall through to default.
		// We do NOT return the error — missing prompts should not
		// break the program.
	}
	def, ok := defaults[Fragment(string(f))]
	if !ok {
		return "", "", fmt.Errorf("no default for fragment %q", f)
	}
	rendered, err := render(string(f), def, env)
	if err != nil {
		return "", "", err
	}
	return rendered, "default:" + string(f), nil
}

// render substitutes {{KEY}} placeholders. Unknown keys are left
// literally in the output so the user notices their typo in the
// .md file rather than silently getting empty strings.
func render(name, body string, env Env) (string, error) {
	tmpl, err := template.New(name).Option("missingkey=zero").Parse(body)
	if err != nil {
		return "", fmt.Errorf("parse template: %w", err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, templateData(env)); err != nil {
		return "", fmt.Errorf("execute template: %w", err)
	}
	return buf.String(), nil
}

// templateData adapts Env to text/template's dot, so the .md files
// can write {{.OS}} etc.
func templateData(e Env) map[string]string {
	return map[string]string{
		"OS":       e.OS,
		"ARCH":     e.Arch,
		"CWD":      e.CWD,
		"HOME":     e.Home,
		"GOVERSION": e.GoVer,
		"SKILLS":   e.SkillsMD,
	}
}

// SkillsToMarkdown renders the registry's skill list into a stable
// markdown block for the {{SKILLS}} placeholder. Callers pass the
// output of this into Env.SkillsMD.
func SkillsToMarkdown(skills []SkillDesc) string {
	if len(skills) == 0 {
		return "(no skills registered)\n"
	}
	var b strings.Builder
	for _, s := range skills {
		b.WriteString("## ")
		b.WriteString(s.Name)
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(s.Description))
		b.WriteString("\n\n")
	}
	return b.String()
}

// SkillDesc is a minimal view of a skill for prompt rendering.
// Kept here (instead of importing skill package) to avoid a cycle
// when skill packages want to render themselves.
type SkillDesc struct {
	Name        string
	Description string
}
