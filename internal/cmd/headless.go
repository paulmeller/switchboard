package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"switchboard/internal/decision"
	"switchboard/internal/provider"
	"switchboard/internal/usage"
)

// HeadlessCmd is one set of flags for every tool's unattended mode.
type HeadlessCmd struct {
	WebhookFlags
	Family     string `arg:"" help:"claude, codex, agy, grok or a configured ACP harness."`
	Profile    string `arg:"" optional:"" help:"Configured profile to pin (default: balance the family)."`
	CWD        string `name:"cwd" help:"Working directory of the run (default: current)."`
	PromptFile string `name:"prompt-file" help:"File holding the prompt, or - for stdin (required)."`
	Yes        bool   `help:"Let the tool act without asking: pass its approval or sandbox bypass flags (ACP harness: approve its permission requests)."`
	Model      string `help:"Model for the run."`
}

const maxPromptBytes = 1 << 20

// headlessJob carries what sb headless needs on each account it tries.
type headlessJob struct{ options provider.HeadlessOptions }

// command translates the job, with prompt, for tool. The reader is the child's
// stdin, nil when the prompt travels another way.
func (h *headlessJob) command(tool, prompt string) ([]string, io.Reader) {
	o := h.options
	if prompt != o.Prompt { // a handoff briefing no longer matches the file
		o.Prompt, o.PromptFile = prompt, ""
	}
	args, via := provider.Headless(tool, o)
	if via == provider.PromptStdin {
		return args, strings.NewReader(prompt)
	}
	return args, nil
}

func (a *App) readPrompt(path string) (string, error) {
	var in io.Reader = a.In
	if path != "-" {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("--prompt-file must be a readable file, or - for stdin")
		}
		f, err := os.Open(path)
		if err != nil {
			return "", errors.New("--prompt-file must be a readable file, or - for stdin")
		}
		defer f.Close()
		in = f
	}
	if in == nil {
		return "", errors.New("no stdin to read the prompt from")
	}
	return readPromptText(in)
}

func readPromptText(in io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(in, maxPromptBytes+1))
	switch {
	case err != nil:
		return "", errors.New("cannot read the prompt")
	case len(raw) > maxPromptBytes:
		return "", errors.New("prompt is larger than 1 MiB")
	case strings.TrimSpace(string(raw)) == "":
		return "", errors.New("prompt is empty")
	case !utf8.Valid(raw) || slices.Contains(raw, 0):
		return "", errors.New("prompt must be UTF-8 text")
	}
	return string(raw), nil
}

func (a *App) headless(c CLI, accountFlag bool) int {
	h := c.Headless
	family := h.Family
	if family != "claude" && family != "codex" && family != "agy" && family != "grok" {
		// Any other name is an ACP harness or invalid.
		return a.headlessHarness(c, accountFlag)
	}
	if h.PromptFile == "" {
		return a.fail(2, "--prompt-file is required (use - for stdin)")
	}
	if invalidHeadlessModel(family, h.Model) {
		return a.fail(2, "invalid --model")
	}
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	if err := a.configureWebhook(&conf.Webhook, h.WebhookFlags); err != nil {
		return a.fail(2, err.Error())
	}
	pin := ""
	if h.Profile != "" {
		if _, ok := conf.Registry.Lookup(provider.Account{Tool: family, Profile: h.Profile}); !ok {
			return a.fail(2, "unknown profile for "+family)
		}
		pin = family + "/" + h.Profile
	}
	if accountFlag {
		account, err := conf.Registry.Parse(c.Account)
		if err != nil || account.Tool != family {
			return a.fail(2, "--account must name a configured account in the selected family")
		}
		if pin != "" && account.ID() != pin {
			return a.fail(2, "choose either a profile or --account")
		}
		pin = account.ID()
	}
	cwd := h.CWD
	if cwd == "" {
		cwd = "."
	}
	cwd, err = filepath.Abs(cwd)
	if info, statErr := os.Stat(cwd); err != nil || statErr != nil || !info.IsDir() {
		return a.fail(2, "--cwd must be an existing directory")
	}
	prompt, err := a.readPrompt(h.PromptFile)
	if err != nil {
		return a.fail(2, err.Error())
	}
	options := provider.HeadlessOptions{CWD: cwd, Model: h.Model, Yes: h.Yes, Prompt: prompt}
	if h.PromptFile != "-" {
		if options.PromptFile, err = filepath.Abs(h.PromptFile); err != nil {
			return a.fail(2, "cannot resolve --prompt-file")
		}
	}
	if _, via := provider.Headless(family, options); via == provider.PromptArgument && len(prompt) > provider.MaxPromptArg {
		return a.fail(2, family+" takes the prompt as an argument, which is limited to 100 KiB")
	}
	// Environment and TOML pins apply only to task routing.
	conf.Pin = pin
	conf.StopAt = stopAt(c)
	var argv []string
	if h.Model != "" {
		argv = []string{"--model", h.Model}
	}
	tiered, refusal := a.tierJob(c, conf, []string{family}, argv)
	if refusal != "" {
		return a.fail(2, refusal)
	}
	conf.Tiered = tiered != nil
	logged := false
	defer func() {
		if !logged {
			a.logDecision(c, conf, decision.Decision{ExplicitFamily: true, Source: "rules", Reason: "routing failed before account selection"})
		}
	}()
	pick, reason, tier, code, err := a.selectJob(c, conf, family, pin, tiered)
	if err != nil {
		return a.fail(code, err.Error())
	}
	logged = true
	if err := checkGitDir(conf.Registry.Spec(pick), options); err != nil {
		return a.fail(2, err.Error())
	}
	// The prompt is never logged: like other explicit launches the task is empty.
	d := decision.Decision{Record: decision.Record{Family: family, Account: pick.ID()}, ExplicitFamily: true, Source: "rules", Reason: reason}
	if pin != "" {
		d.Label = &decision.Label{Family: family, Account: pick.ID()}
	}
	tier.record(&d, tiered)
	job := &headlessJob{options}
	if c.DryRun {
		return a.headlessDryRun(c, job, conf.Registry.Spec(pick), d, tier, tiered)
	}
	a.diagnostic("using " + pick.ID() + tier.using(tiered))
	return a.execWithHandoff(c, conf, d, []string{family}, pick, job, tiered)
}

// checkGitDir reports the run codex exec would refuse: outside a git repository
// without a flag that skips its check.
func checkGitDir(spec provider.Spec, o provider.HeadlessOptions) error {
	if spec.Tool != "codex" || o.Yes || inGitRepo(o.CWD) {
		return nil
	}
	for _, v := range spec.DefaultArgs {
		if v == "--skip-git-repo-check" || v == "--dangerously-bypass-approvals-and-sandbox" || v == "--yolo" {
			return nil
		}
	}
	return errors.New("codex needs a git repository: --cwd is not inside one; pass --yes (adds --skip-git-repo-check and bypasses approvals and the sandbox) or run inside a git repository")
}

// inGitRepo looks for .git (a directory, or a worktree's file) in dir and above.
func inGitRepo(dir string) bool {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+,-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// headlessDryRun prints the command that would run, never the prompt's text.
func (a *App) headlessDryRun(c CLI, job *headlessJob, spec provider.Spec, d decision.Decision, tier tierPick, tiered *tierJob) int {
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	options := job.options
	_, via := provider.Headless(spec.Tool, options)
	options.Prompt = "<prompt>"
	args, _ := provider.Headless(spec.Tool, options)
	args = jobArgs(spec, args, d)
	if err := a.checkModel(c, conf, spec, args); err != nil {
		return a.fail(2, err.Error())
	}
	command := append([]string{spec.Tool}, withDefaultArgs(spec, args)...)
	var file *string
	if job.options.PromptFile != "" {
		file = &job.options.PromptFile
	}
	quoted := []string{}
	for _, v := range command {
		quoted = append(quoted, shellQuote(v))
	}
	line := "cd " + shellQuote(options.CWD) + " && " + strings.Join(quoted, " ")
	if via == provider.PromptStdin {
		source := "-"
		if file != nil {
			source = shellQuote(*file)
		}
		line += " < " + source
	}
	result := map[string]any{"dry_run": true, "tool": spec.Tool, "profile": spec.Profile, "reason": d.Reason, "cwd": options.CWD, "command": command, "prompt_via": via, "prompt_file": file, "approvals_bypassed": options.Yes}
	if id := a.logDecision(c, conf, d); id != "" {
		result["id"] = id
	}
	return a.emit(c, result, []string{spec.ID() + "\t" + line + tier.describe(result, tiered)})
}

func headlessContract() map[string]any {
	return map[string]any{
		"usage":   "sb headless <claude|codex|agy|grok> [profile] --prompt-file FILE|- [--cwd DIR] [--yes] [--model M]",
		"harness": "sb headless <[[acp_harnesses]] name> --prompt-file FILE|- [--cwd DIR] [--yes]: sb is the ACP client; dry run has prompt_via acp and profile empty; --yes approves ACP permission requests, else they are cancelled; exit 0 end_turn, 1 failure or early stop, 2 invalid input, 3 under --stop-at (usage unknown), 128+signal",
		"claude":  "claude -p [--dangerously-skip-permissions] [--model M], prompt on stdin",
		"codex":   "codex exec --cd DIR [--dangerously-bypass-approvals-and-sandbox --skip-git-repo-check] [-m M] -, prompt on stdin",
		"agy":     "agy --disable-slash-commands [--dangerously-skip-permissions | --mode plan] [--model M] --print PROMPT",
		"grok":    "grok --cwd DIR [--always-approve] [-m M] --prompt-file FILE (or --single=PROMPT for stdin and handoffs)",
		"yes":     "sb adds bypass flags only with --yes. Without it, agy gets --mode plan over any default mode. Outside a git repository, sb headless codex exits 2 before launch (including dry runs) unless default_args skips the check or --yes is set",
		"exit":    "the child's status; 2 invalid input or unsupported model; 3 no eligible account",
		"dry_run": "{dry_run, tool, profile, reason, cwd, command, prompt_via: stdin|argument|prompt-file, prompt_file, approvals_bypassed}; the prompt text is never printed",
	}
}

// Antigravity also accepts model labels containing spaces.
func invalidHeadlessModel(family, model string) bool {
	return model != "" && (strings.HasPrefix(model, "-") || strings.ContainsAny(model, "\x00\r\n") || (family != "agy" && !usage.ValidModelID(model)))
}
