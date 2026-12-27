package provider

// HeadlessOptions is one unattended run, independent of the tool.
type HeadlessOptions struct {
	CWD   string // absolute
	Model string
	// Yes consents to the tool running actions without asking. Without it no
	// approval or sandbox bypass flag is passed, and agy runs in plan mode.
	Yes    bool
	Prompt string
	// PromptFile is the absolute path Prompt was read from, or "".
	PromptFile string
}

// Where a translated command takes its prompt from.
const (
	PromptStdin    = "stdin"
	PromptArgument = "argument"
	PromptFlagFile = "prompt-file"
)

// MaxPromptArg is the longest prompt passed as a single argument; Linux limits
// one argument to 128 KiB.
const MaxPromptArg = 100 << 10

// Headless translates o to the tool's non-interactive argv, and says how the
// prompt is delivered. The child also runs in o.CWD.
func Headless(tool string, o HeadlessOptions) ([]string, string) {
	var args []string
	add := func(yes bool, flags ...string) {
		if yes {
			args = append(args, flags...)
		}
	}
	model := o.Model != ""
	switch tool {
	case "claude":
		args = []string{"-p"}
		add(o.Yes, "--dangerously-skip-permissions")
		add(model, "--model", o.Model)
		return args, PromptStdin
	case "codex":
		args = []string{"exec", "--cd", o.CWD}
		add(o.Yes, "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check")
		add(model, "-m", o.Model)
		return append(args, "-"), PromptStdin
	case "agy":
		// A prompt starting with "/" must not expand as a slash command.
		args = []string{"--disable-slash-commands"}
		add(o.Yes, "--dangerously-skip-permissions")
		// Print mode writes files without asking; plan mode denies writes and
		// commands. --sandbox does not (agy 1.5.30).
		add(!o.Yes, "--mode", "plan")
		add(model, "--model", o.Model)
		return append(args, "--print", o.Prompt), PromptArgument
	case "grok":
		args = []string{"--cwd", o.CWD}
		add(o.Yes, "--always-approve")
		add(model, "-m", o.Model)
		if o.PromptFile != "" {
			return append(args, "--prompt-file", o.PromptFile), PromptFlagFile
		}
		return append(args, "--single="+o.Prompt), PromptArgument
	}
	return nil, ""
}
