package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/limits"
	"switchboard/internal/picker"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

// terminal reports whether the launch has a terminal UI that must not be piped.
func (a *App) terminal() bool {
	if a.Terminal != nil {
		return *a.Terminal
	}
	f, ok := a.Out.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

// limitHit is a limit that ended a run. reset is zero when no reset is known.
type limitHit struct {
	kind  string
	reset time.Time
	// fable marks a limit on Claude's separate Fable pool only.
	fable bool
}

// runResult is one finished launch. stdout is the in-memory tail of a captured
// run; like all output it must never be persisted or logged.
type runResult struct {
	code   int
	limit  *limitHit
	stdout []byte
	stderr []byte
}

// launchWatched launches the tool and, unless disabled, cools the account down
// if the run hit a limit. The child's exit status is never changed.
//
// Without a terminal (and always for headless runs) output streams through
// unchanged while bounded in-memory tails are inspected. A terminal UI keeps the
// real file descriptors; only the account's read-only usage is checked after.
func (a *App) launchWatched(conf config.Config, spec provider.Spec, args []string, headless bool, logRun func(code int, elapsed time.Duration, err error)) (runResult, error) {
	capture := headless || !a.terminal()
	run := a.Execute
	var outTail, errTail provider.Tail
	if run == nil && a.acpContext != nil {
		out, errOut := a.Out, a.Err
		if conf.Cooldown.Auto {
			out = io.MultiWriter(&outTail, out)
		}
		errOut = io.MultiWriter(&errTail, errOut)
		run = provider.RunACP(a.acpContext, a.acpDir, a.In, out, errOut)
	}
	if run == nil && capture {
		if headless || conf.Cooldown.Auto {
			run = provider.RunTeeIn(a.childDir, a.In, a.Out, a.Err, &outTail, &errTail)
		} else {
			run = provider.RunWithContext(context.Background(), a.childDir, a.In, a.Out, a.Err)
		}
	}
	start := time.Now()
	code, err := provider.Launch(spec, args, a.Home, a.Env, false, run)
	logRun(code, time.Since(start), err)
	result := runResult{code: code, stdout: outTail.Bytes(), stderr: errTail.Bytes()}
	if err != nil || !conf.Cooldown.Auto || informational(args) {
		return result, err
	}
	now := time.Now()
	var hit limits.Hit
	found := false
	if capture {
		// The combined tail only matters for agy's exit-0 timeout, where the
		// marker and the error can be on different streams.
		both := append(append(append([]byte{}, outTail.Bytes()...), '\n'), errTail.Bytes()...)
		for _, tail := range [][]byte{errTail.Bytes(), outTail.Bytes(), both} {
			if hit, found = limits.Detect(spec.Tool, tail, code, now); found {
				break
			}
		}
		// A successful captured run needs no usage check, nor does one stopped
		// by a signal. Other failures do: claude -p can exit 1 without
		// printing the limit at all.
		if !found && (code == 0 || code >= 128) {
			return result, nil
		}
	}
	result.limit = a.autoCooldown(conf, spec, hit, found, start)
	return result, nil
}

func informational(args []string) bool {
	return len(args) == 1 && (args[0] == "--version" || args[0] == "--help" || args[0] == "-h")
}

// autoCooldown chooses the reset time: the CLI's own output, else the account's
// usage reset, else the configured default. Without a hit from output, only a
// fully used usage window creates a cooldown. It returns the limit, or nil when
// there was none.
func (a *App) autoCooldown(conf config.Config, spec provider.Spec, hit limits.Hit, found bool, start time.Time) *limitHit {
	var until time.Time
	source := hit.Source
	kind := hit.Kind
	if conf.Tiered && found && hit.Fable {
		// A cooldown covers the whole account and would hide its other models. The
		// Fable pool needs none: top is only used on a known reading below the cap.
		limit := &limitHit{kind: kind, fable: true}
		if hit.ResetAt != nil {
			limit.reset = hit.ResetAt.Round(0).UTC()
		}
		a.diagnostic(spec.ID() + " hit its Fable limit; no cooldown set, other Claude models stay available")
		return limit
	}
	if found && hit.ResetAt != nil {
		until = *hit.ResetAt
	} else {
		row, ok := a.accountUsage(conf, spec, start)
		var reset time.Time
		full := false
		if ok {
			// With a printed usage limit, a nearly full window explains it too.
			threshold := 100.0
			if found && kind != limits.RateLimit {
				threshold = conf.UsageExhaustedPct
			}
			reset, full = blockingReset(row, threshold, time.Now())
		}
		switch {
		case !found && !full:
			return nil
		case !found:
			kind = limits.UsageLimit
			if row.BlockedReason != nil && *row.BlockedReason == usage.BlockedCredits {
				kind = limits.OutOfCredits
			}
		}
		if !reset.IsZero() {
			until, source = reset, state.SourceUsage
		} else {
			fallback := conf.Cooldown.Default
			if kind == limits.OutOfCredits {
				fallback = conf.Cooldown.OutOfCredits
			}
			d, _ := time.ParseDuration(fallback) // validated by config.Load
			until, source = time.Now().Add(d), state.SourceDefault
		}
	}
	now := time.Now()
	if max := now.Add(state.MaxCooldown); until.After(max) {
		until = max
	}
	limit := &limitHit{kind: kind}
	if !until.After(now) {
		return limit
	}
	until = until.Round(0).UTC()
	if source != state.SourceDefault {
		limit.reset = until
	}
	id := spec.ID()
	set := false
	err := state.Update(state.Path(a.Home, a.value("XDG_STATE_HOME")), func(s state.State, r state.Reasons) bool {
		if !s[id].Before(until) {
			return false // never shorten an existing cooldown
		}
		s[id] = until
		r[id] = state.Reason{Until: until, Kind: kind, Source: source, SetBy: state.SetByAuto}
		set = true
		return true
	})
	if err != nil {
		fmt.Fprintln(a.Err, "sb: "+id+" hit a limit but the cooldown could not be saved; use sb cooldown")
		return limit
	}
	if set {
		what := "hit its usage limit"
		switch kind {
		case limits.RateLimit:
			what = "hit a rate limit"
		case limits.OutOfCredits:
			what = "is out of credits"
		}
		a.diagnostic(fmt.Sprintf("%s %s; cooldown until %s (from %s)", id, what, sydneyClock(until, now), source))
	}
	return limit
}

// blockingReset reports whether a known window is at or over threshold (or the
// source says the account is blocked), and the latest future reset among those
// windows (zero if none is known).
func blockingReset(row usage.Row, threshold float64, now time.Time) (time.Time, bool) {
	var latest time.Time
	full := row.BlockedReason != nil
	for _, w := range []struct {
		used  *float64
		reset *string
	}{{row.WeeklyUsedPct, row.WeeklyResetsAt}, {row.FiveHourUsedPct, row.FiveHourResetsAt}} {
		if w.used == nil || *w.used < threshold {
			continue
		}
		var at time.Time
		if w.reset != nil {
			at, _ = time.Parse(time.RFC3339, *w.reset)
			if !at.After(now) {
				continue // an old reading of a window that has since reset
			}
		}
		full = true
		if at.After(latest) {
			latest = at
		}
	}
	return latest, full
}

// accountUsage reads one account's read-only usage. A fresh cached row is used
// only if it already shows a fully used window; anything else may predate the
// run, so the source is read again within the usual per-row timeout.
func (a *App) accountUsage(conf config.Config, spec provider.Spec, start time.Time) (usage.Row, bool) {
	now := time.Now()
	ttl, _ := time.ParseDuration(conf.UsageCacheTTL)
	cachePath := filepath.Join(filepath.Dir(state.Path(a.Home, a.value("XDG_STATE_HOME"))), "usage-cache.json")
	if row, ok := picker.Fresh(cachePath, spec.Tool, spec.Profile, ttl, now); ok {
		if _, full := blockingReset(row, 100, now); full {
			return row, true
		}
	}
	source := a.UsageSource
	if source == nil {
		// Only a Claude cache entry written during this run is recent enough.
		claudeTTL, _ := time.ParseDuration(conf.ClaudeUsageCacheTTL)
		source = usage.Live(a.Home, a.Env, conf.Registry, usage.Options{ClaudeCacheTTL: min(claudeTTL, now.Sub(start))})
	}
	for _, row := range usage.Rows(conf.Registry) {
		if row.Tool == spec.Tool && row.Profile == spec.Profile {
			report, code := usage.CollectRows(context.Background(), source, 5*time.Second, now, []usage.Row{row})
			return report.Accounts[0], code == 0
		}
	}
	return usage.Row{}, false
}

// sydneyClock formats a cooldown end like other reset reasons, adding the date
// when it is not today.
func sydneyClock(t, now time.Time) string {
	loc, err := time.LoadLocation("Australia/Sydney")
	if err != nil {
		loc = time.UTC
	}
	t, now = t.In(loc), now.In(loc)
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04 MST")
	}
	return t.Format("Mon 2 Jan 15:04 MST")
}

type statusRow struct {
	provider.Status
	CooldownUntil  *string `json:"cooldown_until"`
	CooldownKind   *string `json:"cooldown_kind"`
	CooldownSource *string `json:"cooldown_source"`
	CooldownSetBy  *string `json:"cooldown_set_by"`
}

// withCooldowns adds the active cooldowns to status rows, returning the human
// column for each ("-" when the account is not cooling down).
func (a *App) withCooldowns(rows []provider.Status) ([]statusRow, []string) {
	path := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	s, err := state.Load(path)
	if err != nil {
		_, _ = io.WriteString(a.Err, "sb: "+err.Error()+"; cooldowns not shown\n")
	}
	reasons := state.LoadReasons(path)
	now := time.Now()
	out, columns := []statusRow{}, []string{}
	for _, r := range rows {
		row := statusRow{Status: r}
		if until := s[r.ID()]; until.After(now) {
			at := sydneyRFC3339(until)
			row.CooldownUntil = &at
			if why, ok := reasons.For(r.ID(), until); ok {
				row.CooldownKind, row.CooldownSource, row.CooldownSetBy = &why.Kind, &why.Source, &why.SetBy
			}
		}
		out, columns = append(out, row), append(columns, a.cooldownColumn(row, now))
	}
	return out, columns
}

func (a *App) cooldownColumn(row statusRow, now time.Time) string {
	if row.CooldownUntil == nil {
		return "-"
	}
	until, err := time.Parse(time.RFC3339, *row.CooldownUntil)
	if err != nil {
		return "-"
	}
	column := "cooldown until " + sydneyClock(until, now)
	switch {
	case row.CooldownSetBy == nil:
	case *row.CooldownSetBy == state.SetByManual:
		column += " (manual)"
	default:
		column += fmt.Sprintf(" (auto: %s, from %s)", *row.CooldownKind, *row.CooldownSource)
	}
	return column
}

// cooldownCommand reports or clears a local cooldown by hand.
func (a *App) cooldownCommand(c CLI, durationFlag bool) int {
	reg, err := a.registry(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	account, err := reg.Parse(c.Cooldown.Account)
	if err != nil {
		return a.fail(2, err.Error())
	}
	path := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	s, err := state.Load(path)
	if err != nil {
		return a.fail(2, err.Error())
	}
	id := account.ID()
	if c.Cooldown.Clear {
		if durationFlag {
			return a.fail(2, "choose --clear or --duration")
		}
		_, present := s[id]
		if !c.DryRun && present {
			if state.Update(path, func(s state.State, r state.Reasons) bool {
				delete(s, id)
				delete(r, id)
				return true
			}) != nil {
				return a.fail(1, "cannot save cooldown")
			}
		}
		line := "\tcooldown cleared"
		if !present {
			line = "\tno cooldown to clear"
		} else if c.DryRun {
			line = "\tcooldown would be cleared"
		}
		return a.emit(c, map[string]any{"account": id, "cleared": present && !c.DryRun, "dry_run": c.DryRun}, []string{id + line})
	}
	if c.Cooldown.Duration <= 0 || c.Cooldown.Duration > state.MaxCooldown {
		return a.fail(2, "duration must be positive and at most 720h")
	}
	until := time.Now().Add(c.Cooldown.Duration).Round(0).UTC()
	if !c.DryRun {
		if state.Update(path, func(s state.State, r state.Reasons) bool {
			s[id] = until
			r[id] = state.Reason{Until: until, Kind: state.KindManual, Source: state.SourceManual, SetBy: state.SetByManual}
			return true
		}) != nil {
			return a.fail(1, "cannot save cooldown")
		}
	}
	return a.emit(c, map[string]any{"account": id, "until": until.Local().Format(time.RFC3339), "dry_run": c.DryRun}, []string{id + "\tcooldown reported"})
}

func sydneyRFC3339(t time.Time) string {
	loc, _ := time.LoadLocation("Australia/Sydney")
	return t.In(loc).Format(time.RFC3339)
}
