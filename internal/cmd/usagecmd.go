package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

// usageTimeout is the per-row limit of sb usage and of --stop-at selection.
const usageTimeout = 5 * time.Second

// usageReport reads usage once and renders its text lines. A non-nil error is a
// local state problem (exit 2).
func (a *App) usageReport(ctx context.Context, c CLI, conf config.Config) (usage.Report, []string, int, error) {
	reg := conf.Registry
	source := a.UsageSource
	if source == nil {
		source = a.liveUsage(c, conf)
	}
	// Live reads and login probes all run concurrently; injected sources (tests)
	// need not be safe for that.
	var r usage.Report
	code := 0
	statuses := []provider.Status{}
	if a.UsageSource != nil {
		r, code = usage.Collect(ctx, source, reg, usageTimeout, time.Now())
	} else {
		probed := make(chan []provider.Status, 1)
		go func() { probed <- a.probeConcurrently(ctx, reg) }()
		started := time.Now()
		r = usage.Report{SchemaVersion: 1, CheckedAt: sydneyRFC3339(started), Accounts: readUsage(ctx, source, usage.Rows(reg), started)}
		if !slices.ContainsFunc(r.Accounts, func(v usage.Row) bool { return v.Source != nil }) {
			code = 1
		}
		statuses = <-probed
	}
	now := time.Now()
	for i := range r.Accounts {
		for _, st := range statuses {
			if st.Tool == r.Accounts[i].Tool && st.Profile == r.Accounts[i].Profile {
				r.Accounts[i].EmailDomain = st.EmailDomain
				break
			}
		}
	}
	restoreLastGood(r.Accounts, filepath.Join(filepath.Dir(state.Path(a.Home, a.value("XDG_STATE_HOME"))), "usage-last-good.json"), c.DryRun)
	history := usage.LoadHistory(filepath.Join(filepath.Dir(state.Path(a.Home, a.value("XDG_STATE_HOME"))), "usage-last-good.json"))
	if c.DryRun {
		history.Add(r.Accounts, now)
	}
	cooldowns, err := state.Load(state.Path(a.Home, a.value("XDG_STATE_HOME")))
	if err != nil {
		return r, nil, 2, err
	}
	lines := []string{"Usage (read-only sources; login is not a credit claim)"}
	table := [][]string{{"Tool", "Account", "Used this week", "Used 5h", "Status", "Last read", "Burn/h", "Stop at", "Domain", "Note"}}
	for i := range r.Accounts {
		v := &r.Accounts[i]
		status := "available"
		if v.BlockedReason != nil && *v.BlockedReason == usage.BlockedCredits {
			status = "out of credits"
		} else if v.BlockedReason != nil || (v.WeeklyUsedPct != nil && *v.WeeklyUsedPct >= conf.UsageExhaustedPct) || (v.FiveHourUsedPct != nil && *v.FiveHourUsedPct >= conf.UsageExhaustedPct) {
			status = "exhausted"
		}
		if until := cooldowns[v.Tool+"/"+v.Profile]; until.After(now) {
			t := sydneyRFC3339(until)
			v.CooldownUntil = &t
			status = "cooldown until " + sydneyClock(until, now)
		}
		humanStatus := status
		note, lastRead := "-", "-"
		if v.Error != nil && !v.Stale && v.CooldownUntil == nil && status == "available" {
			humanStatus = "unavailable"
			note = *v.Error
		}
		if v.Stale && v.LastGoodAt != nil {
			if at, err := time.Parse(time.RFC3339, *v.LastGoodAt); err == nil {
				lastRead = sydneyClock(at, now)
			}
		}
		if v.Error != nil && !v.Stale && v.CooldownUntil == nil && status == "available" {
			status = *v.Error
		}
		if v.Stale {
			if at, err := time.Parse(time.RFC3339, *v.LastGoodAt); err == nil {
				status += "; last read " + sydneyClock(at, now)
			}
		}
		rate, window, stop := history.Burn(*v, now, conf.UsageExhaustedPct)
		v.BurnPctPerHour, v.BurnWindow = rate, window
		burnText, stopText := "n/a", "n/a"
		if rate != nil {
			burnText = fmt.Sprintf("%+.1f%%/h", *rate)
		}
		if stop != nil {
			t := sydneyRFC3339(*stop)
			v.ReachesStopAt = &t
			if !stop.After(now) {
				stopText = "now"
			} else {
				stopText = sydneyClock(*stop, now)
			}
		}
		five := usedPercent(v.FiveHourUsedPct)
		if v.Extra["five_hour_window"] == "none" {
			five = "none (Ultra)"
		}
		weekCell, fiveCell, domain := "-", "-", "-"
		if v.WeeklyUsedPct != nil {
			weekCell = percent(v.WeeklyUsedPct)
		}
		if v.FiveHourUsedPct != nil {
			fiveCell = percent(v.FiveHourUsedPct)
		}
		if v.Extra["five_hour_window"] == "none" {
			fiveCell = "none (Ultra)"
		}
		if v.EmailDomain != nil {
			domain = *v.EmailDomain
		}
		table = append(table, []string{v.Tool, v.Profile, weekCell, fiveCell, humanStatus, lastRead, burnText, stopText, domain, note})
		lines = append(lines, fmt.Sprintf("%s\t%s\tweekly=%s\tfive_hour=%s\t%s\tdomain=%s\tburn=%s\tstop=%s", v.Tool, v.Profile, usedPercent(v.WeeklyUsedPct), five, status, domainText(v.EmailDomain), burnText, stopText))
	}
	if !c.JSON && !c.Plain {
		lines = append(lines[:1], alignedTable(table)...)
	}
	return r, lines, code, nil
}
