package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/decision"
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
	statePath := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	var s state.State
	if pin == "" {
		var err error
		s, err = state.Load(statePath)
		if err != nil {
			return a.fail(2, err.Error())
		}
	}
	logged := false
	defer func() {
		if !logged {
			a.logDecision(c, conf, decision.Decision{ExplicitFamily: true, Source: "rules", Reason: "routing failed before account selection"})
		}
	}()
	pick := provider.Account{}
	reason := "pinned account; usage selection bypassed"
	if pin != "" {
		pick, _ = reg.Parse(pin)
	} else {
		ctx, now := context.Background(), time.Now()
		statuses := []provider.Status{}
		for _, st := range a.statuses(ctx, reg) {
			// Only shared-pool representatives are eligible without a pin.
			if st.Tool == family && reg.Auto(st.Account) {
				statuses = append(statuses, st)
			}
		}
		rows := a.selectionUsage(ctx, c, conf, statuses, s, statePath, now)
		pick, reason, _ = picker.Pick(reg, []string{family}, statuses, s, rows, conf.UsageExhaustedPct, conf.HarvestMinHeadroomPct, conf.HarvestWindowHours, now, conf.Handoff.CodexAccountHop)
		if !pick.Valid() {
			return a.fail(3, "no eligible signed-in account; check sb status and local cooldowns"+codexNote(conf, statuses, s, now))
		}
	}
	d := decision.Decision{Record: decision.Record{Family: family, Account: pick.ID()}, ExplicitFamily: true, Source: "rules", Reason: reason}
	if pin != "" {
		d.Label = &decision.Label{Family: family, Account: pick.ID()}
	}
	logged = true
	result := map[string]string{"tool": pick.Tool, "profile": pick.Profile, "reason": reason}
	if c.DryRun {
		if id := a.logDecision(c, conf, d); id != "" {
			result["id"] = id
		}
		return a.emit(c, result, []string{pick.ID() + "\t" + reason})
	}
	fmt.Fprintf(a.Err, "sb: using %s\n", pick.ID())
	tried := map[string]bool{}
	originalInput := a.In
	defer func() { a.In = originalInput }()
	for n := 0; ; n++ {
		tried[pick.ID()] = true
		if n > 0 {
			a.In = nil
		}
		run, err := a.launchAndLog(c, conf, d, reg.Spec(pick), argv, false)
		if err != nil {
			return a.fail(1, err.Error())
		}
		if a.terminal() || run.limit == nil || run.code == 0 || run.code >= 128 || len(run.stdout) != 0 || pin != "" || !conf.Handoff.Enabled || n >= conf.Handoff.MaxHandoffs {
			return run.code
		}
		if family == "codex" && !conf.Handoff.CodexAccountHop {
			return run.code
		}
		next, _, err := a.nextAccount(context.Background(), c, conf, []string{family}, tried)
		if err != nil || !next.Valid() {
			return run.code
		}
		fmt.Fprintf(a.Err, "sb: handoff %d/%d %s -> %s (%s)\n", n+1, conf.Handoff.MaxHandoffs, pick.ID(), next.ID(), run.limit.kind)
		pick = next
		d = decision.Decision{Record: decision.Record{Family: family, Account: pick.ID()}, ExplicitFamily: true, Source: "rules", Reason: "retry after limit"}
	}
}

// codexNote explains an exit 3 that happened although a Codex account is signed
// in outside cooldown: only the new-run Codex primary rule withholds those.
func codexNote(conf config.Config, statuses []provider.Status, s state.State, now time.Time) string {
	if conf.Handoff.CodexAccountHop {
		return ""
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
	return picker.Cached(ctx, src, filepath.Join(filepath.Dir(statePath), "usage-cache.json"), needed, ttl, 2*time.Second, now, !c.DryRun)
}

func (a *App) liveUsage(c CLI, conf config.Config) usage.Sources {
	ttl, _ := time.ParseDuration(conf.ClaudeUsageCacheTTL) // validated by config.Load
	return usage.Live(a.Home, a.Env, conf.Registry, usage.Options{ClaudeCacheTTL: ttl, ReadOnly: c.DryRun})
}

func (a *App) launchAndLog(c CLI, conf config.Config, d decision.Decision, spec provider.Spec, args []string, headless bool) (runResult, error) {
	if !informational(args) {
		args = withDefaultArgs(spec, args)
	}
	return a.launchWatched(conf, spec, args, headless, func(code int, duration time.Duration, err error) {
		elapsed := duration.Milliseconds()
		if err != nil {
			code = 1
			d.Reason = "launch failed: " + err.Error() + "; " + d.Reason
		}
		d.ExitCode, d.DurationMS = &code, &elapsed
		a.logDecision(c, conf, d)
	})
}
