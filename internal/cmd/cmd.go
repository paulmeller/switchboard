package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"switchboard/internal/decision"
	"switchboard/internal/picker"

	"switchboard/internal/classifier"
	"switchboard/internal/config"
	"switchboard/internal/output"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
	sbguide "switchboard/skills/sb"

	"github.com/alecthomas/kong"
)

const Version = "0.1.13"

type Launch struct {
	Args []string `arg:"" optional:"" sep:"none" help:"Optional profile name, then arguments for the tool after --."`
}
type CLI struct {
	ClassifierProvider string `placeholder:"NAME" help:"Classifier service: typesafe, ai-gateway or off." env:"SB_CLASSIFIER_PROVIDER"`
	ClassifierBaseURL  string `placeholder:"URL" help:"Base URL of a TypeSafe-compatible classifier." env:"SB_CLASSIFIER_BASE_URL"`
	ClassifierModel    string `placeholder:"MODEL" help:"Classifier model." env:"SB_CLASSIFIER_MODEL"`
	JSON               bool   `help:"Print one JSON document."`
	Plain              bool   `help:"Print stable tab-separated rows for scripts."`
	NoInput            bool   `help:"Never prompt for input."`
	DryRun             bool   `help:"Show what would happen without launching or writing state; the choice may still be logged."`
	NoLog              bool   `help:"Do not write this run to the decision log."`
	Version            bool   `help:"Print the sb version."`
	Config             string `placeholder:"PATH" help:"Use this config file." env:"SB_CONFIG"`
	Account            string `placeholder:"TOOL/PROFILE" help:"Use exactly this account; with feedback, the account that was right." env:"SB_ACCOUNT"`
	StopAt             string `name:"stop-at" placeholder:"PERCENT" help:"Skip accounts whose usage is unknown or at or above this percent (97 or 97%); exit 3 if none is left."`
	Tag                string `placeholder:"NAME" help:"Record this run's account, times and usage change under a tag; see sb usage --by-tag."`
	NoModelCheck       bool   `help:"Pass --model through without checking it against the account's model list."`
	Claude             Launch `cmd:"" passthrough:"" help:"Start Claude Code on the account with most room, or one you name."`
	Codex              Launch `cmd:"" passthrough:"" help:"Start Codex on the account with most room, or one you name."`
	Agy                Launch `cmd:"" passthrough:"" help:"Start Antigravity on the account with most room, or one you name."`
	Grok               Launch `cmd:"" passthrough:"" help:"Start Grok on the account with most room, or one you name."`

	ClientRequestID *string `name:"client-request-id" placeholder:"ID" help:"Make retries safe: repeating this ID returns the first result instead of running again."`
	Machine         *string `placeholder:"NAME" help:"Run only if this is the named machine (local, or its hostname)."`

	Status struct {
		Refresh bool `help:"Check logins and quota now instead of using the cached report."`
	} `cmd:"" help:"Show each account's health, quota left and login."`
	Doctor struct{} `cmd:"" help:"Check that the CLIs and accounts are set up; changes nothing."`
	Usage  struct {
		ByTag    bool          `help:"Report runs recorded with --tag instead of live usage."`
		Watch    bool          `help:"Repeat the report until interrupted."`
		Interval time.Duration `help:"Time between --watch reports (at least 1s)." default:"1m"`
		Count    int           `placeholder:"N" help:"Stop --watch after this many reports (0 means no limit)."`
		AlertAt  string        `placeholder:"PERCENT" help:"Warn on stderr when a usage window is at or above this percent."`
	} `cmd:"" help:"Show how much quota each account has used."`
	Models struct {
		Tool    string `arg:"" help:"claude, codex, agy or grok."`
		Profile string `arg:"" optional:"" help:"Configured profile (default: the tool's first account)."`
	} `cmd:"" help:"List the models an account supports."`
	Pick struct {
		Family      string  `arg:"" help:"claude, codex, agy or grok."`
		MinHeadroom float64 `placeholder:"PERCENT" help:"Only accounts known to have at least this percent left (0 to 100)."`
	} `cmd:"" help:"Print the account sb would use next for a tool."`
	Help struct {
		Agent bool `help:"Print the guide for AI agents."`
	} `cmd:"" help:"Show this help, or the guide for AI agents (--agent)."`
	Schema struct{} `cmd:"" help:"Describe every command and output format (use --json)."`
	ACP    struct{} `cmd:"" help:"Run sb as an ACP (Agent Client Protocol) agent over stdio."`
	MCP    struct {
		Action *string `arg:"" optional:"" help:"check: test the configuration and MCP handshake offline."`
	} `cmd:"" help:"Serve sb's tools over MCP on stdio, or test the setup."`
	Classify struct {
		Task string `arg:"" help:"Task text (quote as one argument)."`
	} `cmd:"" help:"Show where a task would be sent, without launching."`
	Feedback struct {
		ID     string `arg:"" help:"Decision ID, or last."`
		OK     bool   `help:"The tool and account were right."`
		Family string `placeholder:"TOOL" help:"The tool that was right: claude, codex, agy or grok."`
	} `cmd:"" help:"Record whether sb chose the right tool and account."`
	Tune struct{} `cmd:"" help:"Report how often routing was right, based on your feedback."`
	Run  struct {
		Task string `arg:"" help:"Task text (quote as one argument)."`
	} `cmd:"" help:"Choose a tool for a task and open it interactively."`
	Jobs JobsCmd `cmd:"" help:"List recorded exec, headless and Rex jobs."`
	Exec struct {
		WebhookFlags
		Task string `arg:"" help:"Task text (quote as one argument)."`
	} `cmd:"" help:"Choose a tool for a task, run it unattended and print the reply."`
	Council  CouncilCmd  `cmd:"" help:"Ask several tools the same question and compare replies."`
	Critic   CriticCmd   `cmd:"" help:"Have one tool do the work and another review it."`
	Headless HeadlessCmd `cmd:"" help:"Run a prompt file unattended on a tool you name."`
	Cooldown struct {
		Account  string        `arg:"" help:"Account as tool/profile, e.g. claude/work."`
		Duration time.Duration `help:"How long to skip the account." default:"1h"`
		Clear    bool          `help:"Use the account again now."`
	} `cmd:"" help:"Skip an account for a while, or clear that (--clear)."`
	Login struct {
		Account string `arg:"" help:"Account as tool/profile, e.g. codex/personal."`
	} `cmd:"" help:"Sign in to an account with the tool's own login."`
	Rex        RexCmd `cmd:"" help:"Run and track jobs in Rex, a terminal session server you provide."`
	Statusline struct {
		Profile string `arg:"" optional:"" help:"Claude profile (default: SB_ACTIVE_ACCOUNT, or the profile matching CLAUDE_CONFIG_DIR; if neither matches, nothing is recorded)."`
	} `cmd:"" help:"Record Claude usage from Claude Code's status line (on stdin)."`
}
type App struct {
	In          io.Reader
	Out, Err    io.Writer
	Home        string
	Env         []string
	Probe       provider.Probe
	Execute     provider.Runner
	UsageSource usage.Source
	// retryable marks a request refused before any launch because usage was
	// unknown under --stop-at; a retry with its request ID runs again.
	retryable bool
	// ModelRunner reads live model lists (tests).
	ModelRunner usage.Runner
	Classifier  classifier.Classifier
	// Terminal overrides terminal detection of Out (tests).
	Terminal *bool
	// report, when set, receives the accounts an exec used (for MCP).
	report     *execReport
	rexLaunch  map[string]any
	acpSignals chan os.Signal
	acpContext context.Context
	acpDir     string
	acpFail    *string
	// childDir is a headless run's working directory.
	childDir string
}

func Main(args []string) int {
	home, e := os.UserHomeDir()
	if e != nil {
		fmt.Fprintln(os.Stderr, "sb: cannot resolve home")
		return 2
	}
	return (&App{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Home: home, Env: os.Environ()}).Run(args)
}

func (a *App) value(k string) string {
	for _, v := range a.Env {
		key, x, ok := strings.Cut(v, "=")
		if ok && key == k {
			return x
		}
	}
	return ""
}

func (a *App) diagnostic(msg string) {
	fmt.Fprintln(a.Err, "sb: "+msg)
}

func (a *App) fail(code int, msg string) int {
	if a.acpFail != nil {
		*a.acpFail = msg
	}
	a.diagnostic(msg)
	return code
}

func normalize(args []string) []string {
	known := map[string]bool{"help": true, "feedback": true, "tune": true, "classify": true, "run": true, "exec": true, "mcp": true, "acp": true, "status": true, "doctor": true, "usage": true, "pick": true, "models": true, "schema": true, "claude": true, "codex": true, "agy": true, "grok": true, "cooldown": true, "login": true, "statusline": true, "jobs": true, "rex": true, "headless": true, "council": true, "critic": true}
	for i := 0; i < len(args); i++ {
		v := args[i]
		if v == "--config" || v == "--account" || v == "--classifier-provider" || v == "--classifier-base-url" || v == "--classifier-model" || v == "--stop-at" || v == "--tag" || v == "--client-request-id" || v == "--machine" {
			i++
			continue
		}
		if v == "--" {
			out := append([]string{}, args[:i]...)
			out = append(out, "run")
			return append(out, args[i:]...)
		}
		if strings.HasPrefix(v, "-") {
			continue
		}
		if !known[v] {
			out := append([]string{}, args[:i]...)
			out = append(out, "run")
			return append(out, args[i:]...)
		}
		break
	}
	return args
}

func (a *App) emit(c CLI, v any, lines []string) int {
	if output.Write(a.Out, c.JSON, v, lines) != nil {
		return a.fail(1, "cannot write output")
	}
	return 0
}

func (a *App) statuses(ctx context.Context, reg provider.Registry) []provider.Status {
	p := a.Probe
	if p == nil {
		p = provider.Live{Home: a.Home, Env: a.Env}
	}
	out := []provider.Status{}
	for _, spec := range reg {
		out = append(out, p.Status(ctx, spec))
	}
	return out
}

type parserExit int

func (a *App) Run(args []string) (code int) {
	defer func() {
		if v := recover(); v != nil {
			if exit, ok := v.(parserExit); ok {
				code = int(exit)
			} else {
				panic(v)
			}
		}
	}()
	// Version is usable without a command. Tool argv after a command is untouched.
	versionOnly, jsonVersion, plainVersion := false, false, false
	for _, arg := range args {
		switch arg {
		case "--version":
			versionOnly = true
		case "--json":
			jsonVersion = true
		case "--plain":
			plainVersion = true
		case "--no-input":
		default:
			versionOnly = false
			goto parsedVersion
		}
	}
parsedVersion:
	if versionOnly {
		if jsonVersion && plainVersion {
			return a.fail(2, "choose --json or --plain")
		}
		return a.emit(CLI{JSON: jsonVersion}, map[string]string{"version": Version}, []string{Version})
	}
	var c CLI
	p, e := kong.New(&c, kong.Name("sb"), kong.Description("Run Claude Code, Codex, Antigravity and Grok on the account with most room."), kong.Help(printHelp), kong.Writers(a.Out, a.Err), kong.Exit(func(code int) { panic(parserExit(code)) }))
	if e != nil {
		return a.fail(2, "cannot initialize commands")
	}
	ctx, e := p.Parse(normalize(args))
	if e != nil {
		return a.fail(2, "invalid arguments; use sb --help")
	}
	// Launchers pass their argv through, so Kong never sees a leading --help.
	// Answer it before config, selection or logging; after -- it is the tool's.
	if family := wantsLauncherHelp(c); family != "" {
		_, _ = p.Parse([]string{"--help", family})
		return 0
	}
	if c.JSON && c.Plain {
		return a.fail(2, "choose --json or --plain")
	}
	base := strings.Fields(ctx.Command())
	if c.ClientRequestID != nil || c.Machine != nil {
		exec := len(base) > 0 && base[0] == "exec"
		rexRun := len(base) > 1 && base[0] == "rex" && base[1] == "run"
		if c.Version || (!exec && !rexRun) {
			return a.fail(2, "--client-request-id and --machine require exec or rex run")
		}
		if c.ClientRequestID != nil && !validRequestID.MatchString(*c.ClientRequestID) {
			return a.fail(2, "clientRequestId must be 1-128 characters from [A-Za-z0-9._:-]")
		}
		if msg := machineError(c.Machine); msg != "" {
			return a.fail(1, msg)
		}
	}
	if c.Version {
		return a.emit(c, map[string]string{"version": Version}, []string{Version})
	}
	if len(base) == 0 {
		return a.fail(2, "a command or task is required; use sb --help")
	}
	name := base[0]
	if msg := checkLaunchFlags(c, name); msg != "" {
		return a.fail(2, msg)
	}
	if name == "help" {
		if c.Help.Agent {
			if _, err := io.WriteString(a.Out, sbguide.Guide); err != nil {
				return a.fail(1, "cannot write output")
			}
			return 0
		}
		_, _ = p.Parse([]string{"--help"})
		return 0
	}
	if name == "schema" {
		return a.emit(c, map[string]any{"schema_version": 1, "commands": schemaNode(p.Model.Node), "exit_codes": map[string]int{"success": 0, "failure": 1, "invalid_input": 2, "no_eligible_account": 3}, "decision_log_contract": decisionContract(), "classification_contract": map[string]string{"id": "decision UUID when successfully logged; otherwise omitted", "family": "launchable tool family", "candidates": "normalized status, cooldown and usage account candidates; skipped (omitted unless set) says why a quota-pool or Codex primary rule excluded one; without [handoff] codex_account_hop a first Codex account that is cooled or exhausted excludes every Codex account, for new runs and handoff targets", "reason": "account selection explanation", "source": "jev|rules", "probability": "chosen family probability|null", "confidence": "Choice confidence|null", "difficulty": "0..2 when independently confident|null", "difficulty_confidence": "0..1|null", "jev": "raw normalized classification when valid", "why": "safe decision explanation"}, "usage_schema_version": 1, "usage_tool": "extensible string", "usage_contract": map[string]any{
			"schema_version": 1, "row_count": "number of configured claude/codex/agy/grok accounts", "tool_accounts": "built-in claude/codex work/personal, implicit agy/personal and grok/cli, or configured per-tool entries in [[tool_accounts]]", "row_timeout": "usage 5s and routing 2s per row (5s under --stop-at); claude rows use 15s and agy rows 20s in both", "checked_at": "RFC3339 Australia/Sydney",
			"burn": "binding-window percentage points per hour over the current cycle, with at least five minutes of samples in the last hour; stop is null if after reset", "entry_keys": map[string]string{"burn_pct_per_hour": "number|null", "burn_window": "weekly|five_hour|null", "reaches_stop_at": "RFC3339 Australia/Sydney|null", "tool": "extensible string", "profile": "string", "account": "string|null", "plan": "configured string|null", "login_ok": "boolean|null", "weekly_used_pct": "number 0..100|null", "weekly_resets_at": "RFC3339|null", "five_hour_used_pct": "number 0..100|null", "five_hour_resets_at": "RFC3339|null", "extra": "object", "source": "string|null", "error": "safe string|null", "blocked_reason": "out_of_credits|usage_limit|rate_limit|null; the source's own account state", "checked_at": "RFC3339 UTC read/fetch time; cache rows use cache read time; error rows use attempt time"}, "sources": "live read-only Codex RPC, Claude claude -p /usage --output-format json built-in slash command (cached claude_usage_cache_ttl, default 3m; fallback statusline snapshot then login only), Antigravity agy --output-format json --print /usage slash command, Grok agent stdio x.ai/billing (cached claude_usage_cache_ttl); unsupported quotas null", "all_source_failure_exit": 1, "partial_success_exit": 0,
		}, "cooldown_contract": cooldownContract(), "status_contract": statusContract(), "guardrails_contract": guardrailsContract(), "jobs_contract": jobsContract(), "council_contract": councilContract(), "headless_contract": headlessContract(), "critic_contract": criticContract(), "handoff_contract": handoffContract(), "precedence": []string{"flags", "environment", "config", "defaults"}}, []string{"sb schema --json"})
	}
	if name == "acp" {
		if c.DryRun {
			return a.fail(2, "acp does not support --dry-run")
		}
		return a.serveACP(c)
	}
	if name == "mcp" {
		if c.MCP.Action != nil && *c.MCP.Action != "check" {
			return a.fail(2, "usage: sb mcp [check]")
		}
		if _, err := a.loadConfig(c); err != nil {
			return a.fail(2, err.Error())
		}
		if c.MCP.Action != nil {
			return a.checkMCP(c)
		}
		return a.serveMCP(c)
	}
	if name == "feedback" || name == "tune" {
		// A routing environment pin is not an explicit feedback correction.
		if name == "feedback" {
			explicit := false
			for _, step := range ctx.Path {
				if step.Flag != nil && step.Flag.Name == "account" && !step.Resolved {
					explicit = true
				}
			}
			if !explicit {
				c.Account = ""
			}
		}
		return a.localReport(c, name)
	}
	if name == "jobs" {
		return a.listJobs(c)
	}
	if name == "pick" {
		return a.pickAccount(c)
	}
	if name == "usage" {
		intervalSet := false
		for _, step := range ctx.Path {
			if step.Flag != nil && step.Flag.Name == "interval" && !step.Resolved {
				intervalSet = true
			}
		}
		return a.usageCommand(c, intervalSet)
	}
	if name == "models" {
		return a.modelsCommand(c)
	}
	if name == "status" {
		return a.statusReport(c)
	}
	if name == "doctor" {
		conf, err := a.loadConfig(c)
		if err != nil {
			return a.fail(2, err.Error())
		}
		checks := []map[string]any{}
		lines := []string{}
		code := 0
		add := func(name string, ok bool, fix string) {
			checks = append(checks, map[string]any{"check": name, "ok": ok, "fix": fix})
			lines = append(lines, fmt.Sprintf("%s\t%t\t%s", name, ok, fix))
			if !ok {
				code = 1
			}
		}
		add("classifier provider "+conf.Classifier.Provider, true, "")
		if conf.Classifier.Provider != "off" {
			present := (classifier.Keys{Home: a.Home, Env: a.value}).Present(conf.Classifier)
			fix := ""
			if !present {
				fix = "Set the configured classifier environment variable, readable key file, or macOS Keychain item; otherwise routing uses rules"
			}
			add("classifier key present", present, fix)
		}
		for _, tool := range []string{"claude", "codex", "agy"} {
			_, e := exec.LookPath(tool)
			add(tool+" binary", e == nil, "Install genuine CLI and add it to PATH")
		}
		// Every configured Grok account must resolve a binary, as at launch.
		found := true
		for _, spec := range conf.Registry {
			if spec.Tool == "grok" {
				env, e := provider.Env(spec, a.Home, a.Env)
				if e == nil {
					_, e = provider.LookTool(spec.Tool, a.Home, env)
				}
				found = found && e == nil
			}
		}
		add("grok binary", found, "Install genuine CLI and add it to PATH or ~/.grok/bin")
		for _, spec := range conf.Registry {
			switch spec.Tool {
			case "claude":
				if spec.ConfigDir != "" {
					info, e := os.Stat(provider.ClaudeDir(spec, a.Home))
					add(spec.ID()+" config_dir", e == nil && info.IsDir(), "Create the configured directory and sign in with CLAUDE_CONFIG_DIR=<dir> claude")
				} else if spec.TokenEnv != "" {
					add(spec.ID()+" "+spec.TokenEnv+" present", a.value(spec.TokenEnv) != "", "Export "+spec.TokenEnv+" in your shell")
				} else {
					key, service := "CLAUDE_OAUTH_TOKEN_1", "claude-oauth-work"
					if spec.Profile == "personal" {
						key, service = "CLAUDE_OAUTH_TOKEN_2", "claude-oauth-personal"
					}
					present := a.value(key) != ""
					if !present && runtime.GOOS == "darwin" {
						present = keychainPresent(service)
					}
					add(spec.ID()+" credentials present", present, "Export "+key+" or set config_dir/token_env in [[tool_accounts]]")
				}
			case "codex":
				info, e := os.Stat(provider.CodexHome(spec, a.Home))
				add("codex "+spec.Profile+" directory", e == nil && info.IsDir(), "Explicit sb codex launch creates the directory")
			case "agy":
				if spec.Home != "" {
					info, e := os.Stat(provider.AgyHome(spec, a.Home))
					add(spec.ID()+" home directory", e == nil && info.IsDir(), "Create the configured home and sign in with the genuine agy CLI using that HOME")
				}
			case "grok":
				if spec.Home != "" {
					info, e := os.Stat(provider.GrokHome(spec, a.Home))
					add(spec.ID()+" home directory", e == nil && info.IsDir(), "Create the configured home and sign in with the genuine grok CLI using that HOME")
				}
			}
		}
		a.harnessChecks(conf, add)
		if e := a.emit(c, map[string]any{"checks": checks}, lines); e != 0 {
			return e
		}
		return code
	}
	if name == "claude" || name == "codex" || name == "agy" || name == "grok" {
		explicit := false
		for _, step := range ctx.Path {
			if step.Flag != nil && step.Flag.Name == "account" && !step.Resolved {
				explicit = true
			}
		}
		return a.launchFamily(c, name, explicit)
	}
	if name == "critic" {
		return a.critic(c)
	}
	if name == "headless" || name == "council" {
		explicit := false
		for _, step := range ctx.Path {
			if step.Flag != nil && step.Flag.Name == "account" && !step.Resolved {
				explicit = true
			}
		}
		if name == "council" {
			if explicit {
				return a.fail(2, "use --members instead of --account")
			}
			return a.council(c)
		}
		return a.headless(c, explicit)
	}
	if name == "login" {
		return a.loginAccount(c)
	}
	if name == "rex" {
		return a.rex(c, base[1:])
	}
	if name == "statusline" {
		return a.recordStatusline(c)
	}
	if name == "cooldown" {
		durationFlag := false
		for _, step := range ctx.Path {
			if step.Flag != nil && step.Flag.Name == "duration" && !step.Resolved {
				durationFlag = true
			}
		}
		return a.cooldownCommand(c, durationFlag)
	}
	statePath := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	s, e := state.Load(statePath)
	if e != nil {
		return a.fail(2, e.Error())
	}
	headless := name == "exec"
	if name == "exec" {
		c.Run.Task = c.Exec.Task
	}
	if name == "classify" {
		c.Run.Task = c.Classify.Task
		c.DryRun = true
	}
	if strings.TrimSpace(c.Run.Task) == "" {
		return a.fail(2, "task must not be empty")
	}
	conf, e := a.loadConfig(c)
	if e != nil {
		return a.fail(2, e.Error())
	}
	if headless {
		if err := a.configureWebhook(&conf.Webhook, c.Exec.WebhookFlags); err != nil {
			return a.fail(2, err.Error())
		}
	}
	if c.ClientRequestID != nil && !c.DryRun {
		return a.once(c, "exec", []string{c.Run.Task, conf.Pin}, func(app *App) int {
			return app.route(c, conf, s, statePath, headless)
		})
	}
	return a.route(c, conf, s, statePath, headless)
}

func (a *App) route(c CLI, conf config.Config, s state.State, statePath string, headless bool) int {
	background := context.Background()
	conf.StopAt = stopAt(c)
	logged := false
	defer func() {
		if !logged {
			a.logDecision(c, conf, decision.Decision{Source: "rules", Reason: "routing failed before account selection"})
		}
	}()
	order, _ := conf.Order(c.Run.Task)
	now := time.Now()
	reason := ""
	pick := provider.Account{}
	source, why := "rules", "rules: classifier off"
	var raw classifier.Result
	candidates := []picker.Candidate{}
	family := ""
	if conf.Pin != "" {
		pick, _ = conf.ParseAccount(conf.Pin)
		p := a.Probe
		if p == nil {
			p = provider.Live{Home: a.Home, Env: a.Env}
		}
		r := p.Status(background, conf.Registry.Spec(pick))
		if r.LoginOK == nil || !*r.LoginOK || !s.Eligible(pick, now) {
			return a.fail(3, "pinned account signed out, unknown login or in cooldown")
		}
		if msg, unknown := a.stopAtPinned(c, conf, pick); msg != "" {
			a.retryable = unknown
			return a.fail(3, msg)
		}
		candidates = append(candidates, picker.Candidate{Account: pick.ID(), Login: r.LoginOK, Chosen: true})
		family, source, why, reason = pick.Tool, "rules", "explicit account pin", "pinned account; usage selection bypassed"
	} else {
		statuses := a.statuses(background, conf.Registry)
		primary := conf.Registry.CodexPrimary()
		eligible := []string{}
		for _, f := range order {
			for _, r := range statuses {
				// Non-representative shared-pool members never add family capacity.
				if r.Tool == f && r.LoginOK != nil && *r.LoginOK && s.Eligible(r.Account, now) && conf.Registry.Auto(r.Account) &&
					// Without codex_account_hop a cooled primary removes Codex capacity.
					(f != "codex" || conf.Handoff.CodexAccountHop || s.Eligible(primary, now)) {
					eligible = append(eligible, f)
					break
				}
			}
		}
		for _, f := range config.Fallback(order, conf.AllowMeteredFallback) {
			for _, e := range eligible {
				if f == e && family == "" {
					family = f
				}
			}
		}
		if len(eligible) == 0 || family == "" {
			return a.fail(3, "no eligible signed-in account; check sb status and local cooldowns"+codexNote(conf, statuses, s, now, nil))
		}
		if conf.Classifier.Provider != "off" {
			classify := a.Classifier
			why = "rules: no key"
			if classify == nil {
				key := (classifier.Keys{Home: a.Home, Env: a.value}).Resolve(conf.Classifier)
				if key != "" {
					classify = classifier.Jev{Key: key, Criteria: conf.Accounts, Endpoint: strings.TrimRight(conf.Classifier.BaseURL, "/") + "/v1/systemone", Model: conf.Classifier.Model}
				}
			}
			if classify != nil {
				raw = classify.Choose(background, c.Run.Task, eligible, conf.AccountFloor)
				why = "rules: invalid classifier response"
				if raw.OK && raw.Probability != nil && *raw.Probability >= 0 && *raw.Probability <= 1 {
					why = "rules: family probability below floor"
					if *raw.Probability >= conf.AccountFloor {
						why = "rules: classifier choice not eligible"
						for _, candidate := range eligible {
							if candidate == raw.Family {
								family = candidate
								reason = "Jev classification"
								source = "jev"
								why = reason
								break
							}
						}
					}
				}
			}
		}
		familyOrder := []string{family}
		for _, f := range config.Fallback(order, conf.AllowMeteredFallback) {
			if f != family {
				familyOrder = append(familyOrder, f)
			}
		}
		// Antigravity /usage is slow and Grok has no account-level quota; fetch only when selected.
		needed := []provider.Status{}
		for _, st := range statuses {
			if (st.Tool != "agy" || family == "agy") && (st.Tool != "grok" || family == "grok") && conf.Registry.Auto(st.Account) {
				needed = append(needed, st)
			}
		}
		rows := a.selectionUsage(background, c, conf, needed, s, statePath, now)
		choose := func() {
			pick, reason, candidates = picker.Pick(conf.Registry, familyOrder, statuses, s, rows, conf.Cap(), conf.HarvestMinHeadroomPct, conf.HarvestWindowHours, now, conf.Handoff.CodexAccountHop, conf.StopAt != nil)
		}
		choose()
		// --stop-at cannot use an unread account, so a skipped Antigravity or Grok
		// family is read once selection gets as far as it.
		if conf.StopAt != nil {
			for _, f := range familyOrder {
				if pick.Valid() && pick.Tool == f {
					break
				}
				if (f != "agy" && f != "grok") || f == family {
					continue
				}
				later := []provider.Status{}
				for _, st := range statuses {
					if st.Tool == f && conf.Registry.Auto(st.Account) {
						later = append(later, st)
					}
				}
				rows = append(rows, a.selectionUsage(background, c, conf, later, s, statePath, now)...)
				choose()
			}
		}
		if !pick.Valid() {
			a.retryable = refusedUnknown(conf, candidates, familyOrder)
			return a.fail(3, "no eligible signed-in account; check sb status and local cooldowns"+stopAtNote(conf, candidates, familyOrder)+codexNote(conf, statuses, s, now, candidates))
		}
		a.reportStopAt(conf, candidates, familyOrder)
		if source == "jev" && pick.Tool != raw.Family {
			source = "rules"
			why = "rules: fallback from " + raw.Family + " (no eligible capacity)"
		}
		family = pick.Tool
	}
	var probability, confidence, difficulty, difficultyConfidence *float64
	if raw.OK {
		difficultyConfidence = raw.DifficultyConfidence
		if source == "jev" {
			probability, confidence = raw.Probability, raw.Confidence
		}
		if raw.DifficultyConfidence != nil && *raw.DifficultyConfidence >= conf.DifficultyFloor {
			difficulty = raw.Difficulty
		}
	}
	result := map[string]any{"family": family, "candidates": candidates, "tool": pick.Tool, "profile": pick.Profile, "reason": reason, "source": source, "why": why, "probability": probability, "confidence": confidence, "difficulty": difficulty, "difficulty_confidence": difficultyConfidence}

	logged = true
	d := decision.Decision{Record: decision.Record{Family: family, Account: pick.ID()}, Source: source, Probability: probability, Confidence: confidence, Difficulty: difficulty, DifficultyConfidence: difficultyConfidence, Reason: reason}
	if conf.Pin != "" {
		d.Label = &decision.Label{Family: family, Account: pick.ID()}
	}
	if c.DryRun {
		if err := a.checkModel(c, conf, conf.Registry.Spec(pick), provider.TaskArgs(pick, c.Run.Task)); err != nil {
			return a.fail(2, err.Error())
		}
		if id := a.logDecision(c, conf, d); id != "" {
			result["id"] = id
		}
	}

	if raw.OK {
		result["jev"] = map[string]any{"choice": raw.Family, "probability": raw.Probability, "confidence": raw.Confidence, "difficulty": raw.Difficulty, "difficulty_confidence": raw.DifficultyConfidence}
	}
	probabilityText := "null"
	if probability != nil {
		probabilityText = fmt.Sprintf("%g", *probability)
	}
	confidenceText := "null"
	if confidence != nil {
		confidenceText = fmt.Sprintf("%g", *confidence)
	}
	line := pick.ID() + "\t" + family + "\t" + source + "\t" + probabilityText + "\t" + confidenceText + "\t" + reason + "\t" + why

	if c.DryRun {
		lines := []string{line}
		for _, v := range candidates {
			login := "unknown"
			if v.Login != nil {
				login = fmt.Sprint(*v.Login)
			}
			reset := func(v *string) string {
				if v == nil {
					return "null"
				}
				return *v
			}
			lines = append(lines, fmt.Sprintf("candidate\t%s\tlogin=%s\tcooldown=%t\tweekly=%s\tweekly_reset=%s\t5h=%s\t5h_reset=%s\texhausted=%t\theadroom=%s\tchosen=%t", v.Account, login, v.Cooldown, usedPercent(v.Weekly), reset(v.WeeklyReset), usedPercent(v.Five), reset(v.FiveReset), v.Exhausted, percent(v.Headroom), v.Chosen))
		}
		if headless {
			note := "handoffs happen only at run time; this shows the first pick"
			switch {
			case conf.Pin != "":
				note = "pinned runs never hand off"
			case !conf.Handoff.Enabled || conf.Handoff.MaxHandoffs == 0 || !conf.Cooldown.Auto:
				note = "handoff is disabled by config"
			}
			fmt.Fprintln(a.Err, "sb: dry-run: "+note)
		}
		return a.emit(c, result, lines)
	}
	fmt.Fprintln(a.Err, "sb: using "+line)
	if headless {
		return a.execWithHandoff(c, conf, d, order, pick, nil)
	}
	run, err := a.launchAndLog(c, conf, d, conf.Registry.Spec(pick), provider.TaskArgs(pick, c.Run.Task), false)
	if err != nil {
		return a.fail(launchCode(err), err.Error())
	}
	return run.code
}

func (a *App) loginAccount(c CLI) int {
	reg, err := a.registry(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	account, err := reg.Parse(c.Login.Account)
	if err != nil {
		return a.fail(2, err.Error())
	}
	spec := reg.Spec(account)
	loginArgs := []string{}
	switch account.Tool {
	case "claude":
		if spec.ConfigDir == "" {
			return a.fail(2, "claude profile requires config_dir in [[tool_accounts]] for CLI-managed login")
		}
		if !c.DryRun {
			if err := os.MkdirAll(provider.ClaudeDir(spec, a.Home), 0o700); err != nil {
				return a.fail(1, "cannot create Claude config_dir")
			}
		}
		loginArgs = []string{"auth", "login"}
	case "codex":
		loginArgs = []string{"login"}
	case "agy":
		if spec.Home != "" && !c.DryRun {
			if err := os.MkdirAll(provider.AgyHome(spec, a.Home), 0o700); err != nil {
				return a.fail(1, "cannot create Antigravity home")
			}
		}
	case "grok":
		if spec.Home != "" && !c.DryRun {
			if err := os.MkdirAll(provider.GrokHome(spec, a.Home), 0o700); err != nil {
				return a.fail(1, "cannot create Grok home")
			}
		}
	}
	if !c.DryRun {
		// The cached status predates this sign-in.
		defer func() { _ = os.Remove(filepath.Join(a.stateDir(), statusCacheFile)) }()
	}
	if c.DryRun {
		code, err := provider.Launch(spec, loginArgs, a.Home, a.Env, true, a.Execute)
		if err != nil {
			return a.fail(code, err.Error())
		}
		return a.emit(c, map[string]any{"account": account.ID(), "tool": account.Tool, "args": loginArgs, "dry_run": true}, []string{account.ID() + "\t" + strings.Join(append([]string{account.Tool}, loginArgs...), " ")})
	}
	code, err := provider.Launch(spec, loginArgs, a.Home, a.Env, false, a.Execute)
	if err != nil {
		return a.fail(code, err.Error())
	}
	return code
}

func (a *App) recordStatusline(c CLI) int {
	in := a.In
	if in == nil {
		in = os.Stdin
	}
	raw, err := io.ReadAll(io.LimitReader(in, 1024*1024))
	if err != nil {
		return a.fail(1, "cannot read statusline input")
	}
	profile := ""
	if c.Account != "" {
		reg, err := a.registry(c)
		if err != nil {
			return a.fail(2, err.Error())
		}
		account, err := reg.Parse(c.Account)
		if err != nil || account.Tool != "claude" {
			return a.fail(2, "--account must name a configured claude/<profile>")
		}
		profile = account.Profile
	} else if c.Statusline.Profile != "" {
		reg, err := a.registry(c)
		if err != nil {
			return a.fail(2, err.Error())
		}
		if _, ok := reg.Lookup(provider.Account{Tool: "claude", Profile: c.Statusline.Profile}); !ok {
			return a.fail(2, "unknown claude profile")
		}
		profile = c.Statusline.Profile
	} else if active := a.value("SB_ACTIVE_ACCOUNT"); strings.HasPrefix(active, "claude/") {
		profile = strings.TrimPrefix(active, "claude/")
		if profile == "plain" {
			profile = ""
		}
	} else if cfgDir := a.value("CLAUDE_CONFIG_DIR"); cfgDir != "" {
		if reg, err := a.registry(c); err == nil {
			for _, spec := range reg {
				if spec.Tool == "claude" && spec.ConfigDir != "" && provider.ClaudeDir(spec, a.Home) == cfgDir {
					profile = spec.Profile
					break
				}
			}
		}
	}
	if profile == "" {
		// No named profile resolves (e.g. a plain interactive session): a status
		// line must never fail, so record nothing and succeed.
		return 0
	}
	data, err := usage.ParseStatusline(raw, time.Now())
	if err != nil {
		// Non-rate-limit statusLine payloads (e.g. initial tick) are a harmless no-op.
		return 0
	}
	if !c.DryRun {
		path := filepath.Join(usage.SnapshotDir(a.Home, a.value("XDG_STATE_HOME")), "claude-"+profile+".json")
		if err := state.SaveJSON(path, data); err != nil {
			return a.fail(1, "cannot save statusline snapshot")
		}
	}
	return 0
}

func schemaNode(n *kong.Node) map[string]any {
	out := map[string]any{"name": n.Name, "help": n.Help}
	flags := []any{}
	for _, f := range n.Flags {
		flags = append(flags, map[string]any{"name": f.Name, "help": f.Help, "default": f.Default, "environment": f.Envs, "type": f.Target.Type().String()})
	}
	out["flags"] = flags
	args := []string{}
	for _, v := range n.Positional {
		args = append(args, v.Name)
	}
	out["arguments"] = args
	children := []any{}
	for _, child := range n.Children {
		children = append(children, schemaNode(child))
	}
	out["children"] = children
	return out
}

func cooldownContract() map[string]any {
	return map[string]any{
		"automatic":        "after a launch hits a rate or usage limit ([cooldown] auto, default true); never on --dry-run; sb keeps the child's exit status",
		"until_precedence": []string{"reset printed by the CLI (captured runs only)", "reset of the account's fully used usage window", "[cooldown] default (1h), or out_of_credits (6h) for a billing stop"},
		"limit":            "at most 720h; automatic cooldowns never shorten an existing one",
		"state":            "cooldowns.json (account to RFC3339) plus cooldown-meta.json (until, kind, source, set_by); no CLI output",
		"status_fields":    map[string]string{"cooldown_until": "RFC3339 Australia/Sydney|null", "cooldown_kind": "rate_limit|usage_limit|out_of_credits|manual|null", "cooldown_source": "<tool> output|live usage|default|manual|null", "cooldown_set_by": "auto|manual|null"},
		"status_plain":     "tool, profile, login, diagnostic, cooldown (- when none), domain=, health=, tab-separated",
		"clear":            "sb cooldown <account> --clear; JSON account, cleared, dry_run",
		"kinds":            "rate_limit|usage_limit|out_of_credits|manual; out_of_credits uses [cooldown] out_of_credits (6h) when no reset is known",
	}
}

func percent(v *float64) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprintf("%g%%", *v)
}

func (a *App) configPath(c CLI) string {
	path := c.Config
	if path == "" {
		path = a.value("SB_CONFIG")
	}
	if path == "" {
		path = config.Path(a.Home, a.value("XDG_CONFIG_HOME"))
	}
	return path
}

// registry loads only the account set; routing pins and classifier overrides
// are irrelevant to status, usage and cooldown reports.
func (a *App) registry(c CLI) (provider.Registry, error) {
	conf, err := config.Load(a.configPath(c), "", "")
	return conf.Registry, err
}

func (a *App) loadConfig(c CLI) (config.Config, error) {
	return config.Load(a.configPath(c), a.value("SB_ACCOUNT"), c.Account,
		config.Classifier{Provider: a.value("SB_CLASSIFIER_PROVIDER"), BaseURL: a.value("SB_CLASSIFIER_BASE_URL"), Model: a.value("SB_CLASSIFIER_MODEL")},
		config.Classifier{Provider: c.ClassifierProvider, BaseURL: c.ClassifierBaseURL, Model: c.ClassifierModel})
}

func usedPercent(v *float64) string {
	if v == nil {
		return "null"
	}
	return "used:" + percent(v)
}

func domainText(v *string) string {
	if v == nil {
		return "null"
	}
	return *v
}

func alignedTable(rows [][]string) []string {
	var b bytes.Buffer
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, row := range rows {
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}
	_ = w.Flush()
	return strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
}
