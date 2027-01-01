package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/decision"
	"switchboard/internal/handoff"
	"switchboard/internal/picker"
	"switchboard/internal/provider"
	"switchboard/internal/state"
)

// execReport is what MCP sb_exec returns besides output: ids and kinds only.
type execReport struct {
	Account  string        `json:"account"`         // account that ran last
	Limit    string        `json:"limit,omitempty"` // set if that run also ended on a limit
	Handoffs []handoffStep `json:"handoffs"`
}

type handoffStep struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

// execWithHandoff runs a headless job and, while the running account hits a
// limit, continues it on the next eligible one. The exit status is always the
// last child's. h is nil for sb exec; for sb headless it supplies the prompt and
// per-tool argv, and keeps the job within its family. tiered is nil unless the
// job is routed by tier; it then may also move down a tier.
func (a *App) execWithHandoff(c CLI, conf config.Config, d decision.Decision, order []string, pick provider.Account, h *headlessJob, tiered *tierJob) (code int) {
	// An interrupt or termination of sb ends the job; it must not start another.
	parent := context.Background()
	if a.acpContext != nil {
		parent = a.acpContext
	}
	ctx, stop := context.WithCancel(parent)
	if a.acpContext == nil {
		stop()
		ctx, stop = signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	}
	defer stop()

	task := c.Run.Task
	if h != nil {
		task = h.options.Prompt
	}
	job, prompt, max := pick.Tool, task, conf.Handoff.MaxHandoffs
	tried := map[string]bool{}
	codexLimited := false
	app := *a
	if h != nil {
		app.childDir = h.options.CWD
	}
	var last runResult
	if a.acpContext == nil {
		app.Env = a.childEnv(conf.Webhook)
		defer a.track(c, conf.Webhook, app.childDir, &code, &last)()
	}
	for n := 0; ; n++ {
		args := provider.HeadlessArgs(pick, prompt)
		if h != nil {
			args, app.In = h.command(pick.Tool, prompt)
		}
		run, err := app.launchAndLog(c, conf, d, conf.Registry.Spec(pick), args, true)
		last = run
		if err != nil {
			return a.fail(launchCode(err), err.Error())
		}
		if a.report != nil {
			a.report.Account, a.report.Limit = pick.ID(), ""
			if run.limit != nil {
				a.report.Limit = run.limit.kind
			}
		}
		if a.acpFail != nil && run.code != 0 {
			reason := fmt.Sprintf("%s exited %d", pick.ID(), run.code)
			if pick.Tool == "codex" && (strings.Contains(string(run.stderr), "Not inside a trusted directory") || strings.Contains(string(run.stderr), "--skip-git-repo-check was not specified")) {
				reason += " (Codex refuses to run outside a trusted git directory)"
			} else {
				reason += "; see sb's stderr log"
			}
			*a.acpFail = reason
		}
		switch {
		case run.limit == nil || run.code >= 128 || ctx.Err() != nil:
			return run.code
		case conf.Pin != "":
			fmt.Fprintln(a.Err, "sb: handoff is disabled for pinned runs")
			return run.code
		case !conf.Handoff.Enabled || max == 0:
			return run.code
		case n >= max:
			a.fail(run.code, fmt.Sprintf("handoff stopped: max_handoffs (%d) reached; exit status %d", max, run.code))
			return run.code
		}
		markUsed(tried, pick.ID(), run)
		codexLimited = codexLimited || pick.Tool == "codex"
		codex := !codexLimited || conf.Handoff.CodexAccountHop
		families := handoff.Families(order, pick.Tool, job, conf.AllowMeteredFallback, codex)
		if h != nil {
			families = nil
			if codex || job != "codex" {
				families = []string{job}
			}
		}
		var next provider.Account
		var held bool
		var tier tierPick
		if tiered == nil {
			next, held, err = a.nextAccount(ctx, c, conf, families, tried)
		} else {
			after := tiered.from(d)
			if !codex {
				after.families = slices.DeleteFunc(slices.Clone(after.families), func(f string) bool { return f == "codex" })
			}
			tier, err = a.nextTier(ctx, c, conf, after, tried)
			next = tier.account
		}
		if ctx.Err() != nil {
			return run.code
		}
		if err != nil {
			a.fail(run.code, fmt.Sprintf("handoff stopped: %v; exit status %d", err, run.code))
			return run.code
		}
		why := "handoff from " + pick.ID() + ": " + run.limit.kind
		if !next.Valid() {
			a.logDecision(c, conf, decision.Decision{Source: "rules", Reason: why + "; no eligible account"})
			note := ""
			switch {
			case !codex:
				note = " (other Codex accounts are not used: [handoff] codex_account_hop is off)"
			case held:
				note = " (Codex primary " + conf.Registry.CodexPrimary().ID() + " is limited, so no Codex account is used: [handoff] codex_account_hop is off)"
			}
			a.fail(run.code, fmt.Sprintf("handoff stopped: no eligible account to continue from %s%s; exit status %d", pick.ID(), note, run.code))
			return run.code
		}
		if h != nil {
			if err := checkGitDir(conf.Registry.Spec(next), h.options); err != nil {
				return a.fail(2, err.Error())
			}
		}
		reset, detail := "", run.limit.kind
		if !run.limit.reset.IsZero() {
			reset = sydneyClock(run.limit.reset, time.Now())
			detail += ", resets " + reset
		}
		// A headless run that printed only its limit did no work to hand over.
		if len(run.stdout) == 0 || (h != nil && onlyLimitText(pick.Tool, run.stdout)) {
			prompt = task
		} else {
			prompt = handoff.Briefing{
				Task: task, Previous: pick.ID(), Kind: run.limit.kind, Reset: reset,
				Number: n + 1, Max: max,
				Git: handoff.ReadGitDir(ctx, a.Env, app.gitDir()), Output: run.stdout,
			}.Text(conf.Handoff.BriefingMaxBytes)
		}
		if ctx.Err() != nil {
			return run.code
		}
		fmt.Fprintf(a.Err, "sb: handoff %d/%d %s -> %s (%s)\n", n+1, max, pick.ID(), next.ID(), detail)
		if a.report != nil {
			a.report.Handoffs = append(a.report.Handoffs, handoffStep{From: pick.ID(), To: next.ID(), Kind: run.limit.kind})
		}
		d = decision.Decision{Record: decision.Record{Family: next.Tool, Account: next.ID()}, ExplicitFamily: h != nil, Source: "rules", Reason: why}
		tier.record(&d, tiered)
		pick = next
		if tiered != nil {
			a.diagnostic("using " + pick.ID() + tier.using(tiered))
		}
		// The first run may have consumed part of stdin; later ones get none.
		app.In = nil
	}
}

func (a *App) gitDir() string {
	if a.childDir != "" {
		return a.childDir
	}
	return a.acpDir
}

// nextAccount applies routing's own eligibility and ranking to each family in
// turn, skipping accounts this job already used. Only auto-eligible accounts are
// considered, so shared quota pool rules hold. A zero account means none; held
// then says the Codex primary rule withheld a signed-in account.
func (a *App) nextAccount(ctx context.Context, c CLI, conf config.Config, families []string, tried map[string]bool) (next provider.Account, held bool, err error) {
	statePath := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	s, err := state.Load(statePath)
	if err != nil {
		return provider.Account{}, false, err
	}
	probe := a.Probe
	if probe == nil {
		probe = provider.Live{Home: a.Home, Env: a.Env}
	}
	now := time.Now()
	for _, family := range families {
		statuses := []provider.Status{}
		for _, spec := range conf.Registry {
			if spec.Tool == family && !tried[spec.ID()] && conf.Registry.Auto(spec.Account) && s.Eligible(spec.Account, now) {
				statuses = append(statuses, probe.Status(ctx, spec))
			}
		}
		if len(statuses) == 0 {
			continue
		}
		rows := a.selectionUsage(ctx, c, conf, statuses, s, statePath, now)
		// The Codex primary rule covers handoff targets too. Separately, the
		// families passed in omit Codex once this job has hit a Codex limit.
		pick, _, candidates := picker.Pick(conf.Registry, []string{family}, statuses, s, rows, conf.Cap(), conf.HarvestMinHeadroomPct, conf.HarvestWindowHours, now, conf.Handoff.CodexAccountHop, conf.StopAt != nil)
		a.reportStopAt(conf, candidates, []string{family})
		if pick.Valid() {
			return pick, false, nil
		}
		held = held || (family == "codex" && codexNote(conf, statuses, s, now, candidates) != "")
	}
	return provider.Account{}, held, nil
}

func handoffContract() map[string]any {
	return map[string]any{
		"applies_to":    "sb exec and MCP sb_exec, unpinned, when a run ends on a detected rate or usage limit (needs [cooldown] auto); never on --dry-run",
		"config":        map[string]any{"enabled": true, "max_handoffs": 2, "codex_account_hop": false, "briefing_max_bytes": 8192},
		"order":         []string{"other eligible accounts in the same family, usual ranking", "other families in the usual fallback order; never into agy; grok only if selected or allow_metered_fallback"},
		"codex":         "after a Codex limit no other Codex account is used unless codex_account_hop; the same key keeps a cooled or exhausted Codex primary from being replaced, in new runs and handoff targets (classification_contract.candidates)",
		"exit_status":   "the last child's, including when no account is left or max_handoffs is reached; 3 stays 'nothing could be launched'",
		"stderr":        "sb: handoff <n>/<max> <from> -> <to> (<kind>[, resets <time>])",
		"briefing":      "in memory and the next child's argv only; never written by sb",
		"mcp_last_item": map[string]string{"account": "id that ran last", "limit": "rate_limit|usage_limit; omitted if the last run hit none", "handoffs": "array of {from, to, kind}"},
	}
}
