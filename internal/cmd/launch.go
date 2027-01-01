package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/decision"
	"switchboard/internal/limits"
	"switchboard/internal/picker"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

func (a *App) launchFamily(c CLI, family string, accountFlag bool) int {
	argv := c.Claude.Args
	switch family {
	case "codex":
		argv = c.Codex.Args
	case "agy":
		argv = c.Agy.Args
	case "grok":
		argv = c.Grok.Args
	}
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	reg := conf.Registry
	pin := ""
	positionalPin := false
	if len(argv) > 0 {
		if _, ok := reg.Lookup(provider.Account{Tool: family, Profile: argv[0]}); ok {
			pin = family + "/" + argv[0]
			positionalPin = true
			argv = argv[1:]
		}
	}
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if accountFlag {
		account, err := reg.Parse(c.Account)
		if err != nil || account.Tool != family {
			return a.fail(2, "--account must name a configured account in the selected family")
		}
		if positionalPin && account.ID() != pin {
			return a.fail(2, "choose either a positional profile or --account")
		}
		pin = account.ID()
	}
	// Environment and TOML pins apply only to task routing.
	conf.Pin = pin
	conf.StopAt = stopAt(c)
	job, refusal := a.tierJob(c, conf, []string{family}, argv)
	if refusal != "" {
		return a.fail(2, refusal)
	}
	conf.Tiered = job != nil
	logged := false
	defer func() {
		if !logged {
			a.logDecision(c, conf, decision.Decision{ExplicitFamily: true, Source: "rules", Reason: "routing failed before account selection"})
		}
	}()
	pick, reason, tier, code, err := a.selectJob(c, conf, family, pin, job)
	if err != nil {
		return a.fail(code, err.Error())
	}
	d := decision.Decision{Record: decision.Record{Family: family, Account: pick.ID()}, ExplicitFamily: true, Source: "rules", Reason: reason}
	if pin != "" {
		d.Label = &decision.Label{Family: family, Account: pick.ID()}
	}
	tier.record(&d, job)
	logged = true
	result := map[string]any{"tool": pick.Tool, "profile": pick.Profile, "reason": reason}
	if c.DryRun {
		if err := a.checkModel(c, conf, reg.Spec(pick), jobArgs(reg.Spec(pick), argv, d)); err != nil {
			return a.fail(2, err.Error())
		}
		if id := a.logDecision(c, conf, d); id != "" {
			result["id"] = id
		}
		return a.emit(c, result, []string{pick.ID() + "\t" + reason + tier.describe(result, job)})
	}
	fmt.Fprintf(a.Err, "sb: using %s%s\n", pick.ID(), tier.using(job))
	tried := map[string]bool{}
	originalInput := a.In
	defer func() { a.In = originalInput }()
	for n := 0; ; n++ {
		if n > 0 {
			a.In = nil
		}
		run, err := a.launchAndLog(c, conf, d, reg.Spec(pick), argv, false)
		if err != nil {
			return a.fail(launchCode(err), err.Error())
		}
		if run.limit == nil || run.code == 0 || run.code >= 128 {
			return run.code
		}
		markUsed(tried, pick.ID(), run)
		if pin != "" {
			fmt.Fprintf(a.Err, "sb: %s is pinned; not failing over (run without the pin to use another account)\n", pick.ID())
			return run.code
		}
		if !conf.Handoff.Enabled || n >= conf.Handoff.MaxHandoffs {
			return run.code
		}
		if family == "codex" && !conf.Handoff.CodexAccountHop {
			fmt.Fprintln(a.Err, "sb: not failing over to another Codex account: [handoff] codex_account_hop is off")
			return run.code
		}
		// A terminal session is never restarted behind the user's back, and a run
		// that already printed results is not repeated.
		if a.terminal() {
			fmt.Fprintf(a.Err, "sb: interactive session not restarted; the next unpinned sb %s skips %s\n", family, pick.ID())
			return run.code
		}
		if !onlyLimitText(pick.Tool, run.stdout) {
			fmt.Fprintln(a.Err, "sb: not retrying: the run already wrote output")
			return run.code
		}
		var next provider.Account
		if job == nil {
			next, _, err = a.nextAccount(context.Background(), c, conf, []string{family}, tried)
		} else {
			tier, err = a.nextTier(context.Background(), c, conf, job.from(d), tried)
			next = tier.account
		}
		if err != nil || !next.Valid() {
			fmt.Fprintf(a.Err, "sb: no eligible %s account to fail over to\n", family)
			return run.code
		}
		fmt.Fprintf(a.Err, "sb: handoff %d/%d %s -> %s (%s)\n", n+1, conf.Handoff.MaxHandoffs, pick.ID(), next.ID(), run.limit.kind)
		pick = next
		d = decision.Decision{Record: decision.Record{Family: family, Account: pick.ID()}, ExplicitFamily: true, Source: "rules", Reason: "retry after limit"}
		tier.record(&d, job)
		if job != nil {
			a.diagnostic("using " + pick.ID() + tier.using(job))
		}
	}
}

// selectJob is selectFamily, or tier selection for a tiered job.
func (a *App) selectJob(c CLI, conf config.Config, family, pin string, job *tierJob) (provider.Account, string, tierPick, int, error) {
	if job == nil {
		pick, reason, code, err := a.selectFamily(c, conf, family, pin)
		return pick, reason, tierPick{}, code, err
	}
	t, code := a.selectTier(c, conf, job, pin)
	if code != 0 {
		return provider.Account{}, "", t, code, errors.New(t.reason)
	}
	return t.account, t.reason, t, 0, nil
}

// jobArgs is argv plus the model of the tier the decision used, if any.
func jobArgs(spec provider.Spec, args []string, d decision.Decision) []string {
	if d.TierUsed == "" || informational(args) {
		return args
	}
	return withTierModel(spec, args, d.Model)
}

// selectFamily returns the pinned account, else the best eligible account of the
// family. On error the int is the exit code.
func (a *App) selectFamily(c CLI, conf config.Config, family, pin string) (provider.Account, string, int, error) {
	reg := conf.Registry
	none := provider.Account{}
	if pin != "" {
		pick, _ := reg.Parse(pin)
		if msg, _ := a.stopAtPinned(c, conf, pick); msg != "" {
			return none, "", 3, errors.New(msg)
		}
		return pick, "pinned account; usage selection bypassed", 0, nil
	}
	statePath := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	s, err := state.Load(statePath)
	if err != nil {
		return none, "", 2, err
	}
	ctx, now := context.Background(), time.Now()
	statuses := []provider.Status{}
	for _, st := range a.statuses(ctx, reg) {
		// Only shared-pool representatives are eligible without a pin.
		if st.Tool == family && reg.Auto(st.Account) {
			statuses = append(statuses, st)
		}
	}
	rows := a.selectionUsage(ctx, c, conf, statuses, s, statePath, now)
	pick, reason, candidates := picker.Pick(reg, []string{family}, statuses, s, rows, conf.Cap(), conf.HarvestMinHeadroomPct, conf.HarvestWindowHours, now, conf.Handoff.CodexAccountHop, conf.StopAt != nil)
	if !pick.Valid() {
		return none, "", 3, errors.New("no eligible signed-in account; check sb status and local cooldowns" + stopAtNote(conf, candidates, []string{family}) + codexNote(conf, statuses, s, now, candidates))
	}
	a.reportStopAt(conf, candidates, []string{family})
	return pick, reason, 0, nil
}

// onlyLimitText reports whether stdout holds nothing but the tool's plain-text
// limit message (claude -p prints it there), so retrying loses and duplicates
// no result. JSON output is never retried: a second document would break readers.
func onlyLimitText(tool string, stdout []byte) bool {
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if line[0] == '{' {
			return false
		}
		if _, ok := limits.Detect(tool, line, 1, time.Now()); !ok {
			return false
		}
	}
	return true
}

// codexNote explains an exit 3 that happened although a Codex account is signed
// in outside cooldown: only the new-run Codex primary rule withholds those.
func codexNote(conf config.Config, statuses []provider.Status, s state.State, now time.Time, candidates []picker.Candidate) string {
	if conf.Handoff.CodexAccountHop {
		return ""
	}
	// Under --stop-at unknown usage also withholds accounts, so blame the primary
	// only when it is limited.
	if conf.StopAt != nil {
		primary := conf.Registry.CodexPrimary().ID()
		for _, v := range candidates {
			if v.Account == primary && !v.Cooldown && !v.Exhausted {
				return ""
			}
		}
	}
	for _, st := range statuses {
		if st.Tool == "codex" && st.LoginOK != nil && *st.LoginOK && s.Eligible(st.Account, now) {
			return " (Codex primary " + conf.Registry.CodexPrimary().ID() + " is limited and [handoff] codex_account_hop is off; pin with --account to use a Codex account)"
		}
	}
	return ""
}

func (a *App) selectionUsage(ctx context.Context, c CLI, conf config.Config, statuses []provider.Status, s state.State, statePath string, now time.Time) []usage.Row {
	needed := []usage.Row{}
	for _, r := range usage.Rows(conf.Registry) {
		for _, st := range statuses {
			if st.Tool == r.Tool && st.Profile == r.Profile && st.LoginOK != nil && *st.LoginOK && s.Eligible(st.Account, now) {
				needed = append(needed, r)
			}
		}
	}
	src := a.UsageSource
	if src == nil {
		src = a.liveUsage(c, conf)
	}
	ttl, _ := time.ParseDuration(conf.UsageCacheTTL)
	// Selection is quick by default: unread usage stays eligible. --stop-at
	// refuses it, so there a read gets as long as sb usage allows. Sources that
	// need longer raise either limit themselves.
	timeout := 2 * time.Second
	if conf.StopAt != nil {
		timeout = usageTimeout
	}
	return picker.Cached(ctx, src, filepath.Join(filepath.Dir(statePath), "usage-cache.json"), needed, ttl, timeout, now, !c.DryRun, conf.StopAt != nil)
}

func (a *App) liveUsage(c CLI, conf config.Config) usage.Sources {
	ttl, _ := time.ParseDuration(conf.ClaudeUsageCacheTTL) // validated by config.Load
	return usage.Live(a.Home, a.Env, conf.Registry, usage.Options{ClaudeCacheTTL: ttl, ReadOnly: c.DryRun})
}

func (a *App) launchAndLog(c CLI, conf config.Config, d decision.Decision, spec provider.Spec, args []string, headless bool) (runResult, error) {
	args = jobArgs(spec, args, d)
	if err := a.checkModel(c, conf, spec, args); err != nil {
		d.Reason = err.Error() + "; " + d.Reason
		code := 2
		d.ExitCode = &code
		a.logDecision(c, conf, d)
		return runResult{code: code}, err
	}
	if !informational(args) {
		args = withDefaultArgs(spec, args)
	}
	record := a.startTag(c, conf, spec, args)
	return a.launchWatched(conf, spec, args, headless, func(code int, duration time.Duration, err error) {
		elapsed := duration.Milliseconds()
		if err != nil {
			code = 1
			d.Reason = "launch failed: " + err.Error() + "; " + d.Reason
		}
		d.ExitCode, d.DurationMS = &code, &elapsed
		a.logDecision(c, conf, d)
		record(code)
	})
}
