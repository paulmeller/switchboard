package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

// Health values. "ok" needs a quota reading with room left: a login alone never
// implies usable credits.
const (
	healthOK       = "ok"
	healthCooldown = "cooldown"
	healthCredits  = "out_of_credits"
	healthUnknown  = "unknown"
	healthSignOut  = "signed_out"
)

// health is an account's ability to run now, with the reason and, when known,
// the time it should recover.
type health struct {
	Health string  `json:"health"`
	Reason *string `json:"health_reason"`
	Until  *string `json:"health_until"`
}

// accountHealth combines login, the local cooldown and the latest quota reading.
// row is nil when no reading exists. exhausted is usage_exhausted_pct, so health
// is never "ok" for an account that selection would skip.
func accountHealth(st statusRow, row *usage.Row, exhausted float64, now time.Time) health {
	named := func(v, reason string, until *string) health {
		return health{Health: v, Reason: &reason, Until: until}
	}
	if st.LoginOK != nil && !*st.LoginOK {
		return health{Health: healthSignOut}
	}
	if st.CooldownUntil != nil {
		reason := healthCooldown
		if st.CooldownKind != nil {
			reason = *st.CooldownKind
		}
		if reason == usage.BlockedCredits {
			return named(healthCredits, reason, st.CooldownUntil)
		}
		return named(healthCooldown, reason, st.CooldownUntil)
	}
	if row == nil || (row.WeeklyUsedPct == nil && row.FiveHourUsedPct == nil && row.BlockedReason == nil) {
		return health{Health: healthUnknown}
	}
	reset, full := blockingReset(*row, exhausted, now)
	if !full {
		if st.LoginOK == nil {
			return health{Health: healthUnknown}
		}
		return health{Health: healthOK}
	}
	var until *string
	if !reset.IsZero() {
		v := sydneyRFC3339(reset)
		until = &v
	}
	if row.BlockedReason != nil {
		if *row.BlockedReason == usage.BlockedCredits {
			return named(healthCredits, usage.BlockedCredits, until)
		}
		return named(healthCooldown, *row.BlockedReason, until)
	}
	return named(healthCooldown, usage.BlockedUsage, until)
}

// describe is the human form of health.
func (h health) describe(now time.Time) string {
	text := strings.ReplaceAll(h.Health, "_", " ")
	if h.Health == healthCooldown && h.Reason != nil {
		text += " (" + strings.ReplaceAll(*h.Reason, "_", " ") + ")"
	}
	if h.Until != nil {
		if at, err := time.Parse(time.RFC3339, *h.Until); err == nil {
			text += " until " + sydneyClock(at, now)
		}
	}
	return text
}

// healthSource is the quota source for status. A fake probe without a fake
// source (tests) reads nothing rather than the real CLIs.
func (a *App) healthSource(c CLI, conf config.Config) usage.Source {
	if a.UsageSource != nil {
		return a.UsageSource
	}
	if a.Probe != nil {
		return usage.Sources{}
	}
	return a.liveUsage(c, conf)
}

// readUsage reads the given rows concurrently; each row keeps its own timeout.
func readUsage(ctx context.Context, source usage.Source, rows []usage.Row, now time.Time) []usage.Row {
	out := make([]usage.Row, len(rows))
	var wg sync.WaitGroup
	for i := range rows {
		wg.Add(1)
		go func() {
			defer wg.Done()
			report, _ := usage.CollectRows(ctx, source, 5*time.Second, now, []usage.Row{rows[i]})
			out[i] = report.Accounts[0]
		}()
	}
	wg.Wait()
	return out
}

func (a *App) probeConcurrently(ctx context.Context, reg provider.Registry) []provider.Status {
	p := a.Probe
	if p == nil {
		p = provider.Live{Home: a.Home, Env: a.Env}
	} else {
		return a.statuses(ctx, reg) // injected probes need not be concurrency-safe
	}
	out := make([]provider.Status, len(reg))
	var wg sync.WaitGroup
	for i, spec := range reg {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = p.Status(ctx, spec)
		}()
	}
	wg.Wait()
	return out
}

type statusEntry struct {
	statusRow
	health
}

// gatherStatus probes logins and reads quota for accounts not signed out.
func (a *App) gatherStatus(ctx context.Context, c CLI, conf config.Config, now time.Time) []statusEntry {
	statuses := a.probeConcurrently(ctx, conf.Registry)
	needed := []usage.Row{}
	for _, row := range usage.Rows(conf.Registry) {
		for _, st := range statuses {
			if st.Tool == row.Tool && st.Profile == row.Profile && st.LoginOK != nil && *st.LoginOK {
				needed = append(needed, row)
			}
		}
	}
	rows := readUsage(ctx, a.healthSource(c, conf), needed, now)
	cooled, _ := a.withCooldowns(statuses)
	out := []statusEntry{}
	for _, st := range cooled {
		var reading *usage.Row
		for i := range rows {
			if rows[i].Tool == st.Tool && rows[i].Profile == st.Profile {
				reading = &rows[i]
			}
		}
		out = append(out, statusEntry{st, accountHealth(st, reading, conf.UsageExhaustedPct, now)})
	}
	if !c.DryRun {
		path := filepath.Join(filepath.Dir(state.Path(a.Home, a.value("XDG_STATE_HOME"))), "usage-last-good.json")
		history := usage.LoadHistory(path)
		history.Add(rows, now)
		if len(history) > 0 {
			history.Save(path)
		}
	}
	return out
}

func (a *App) statusReport(c CLI) int {
	conf, err := config.Load(a.configPath(c), "", "")
	if err != nil {
		return a.fail(2, err.Error())
	}
	now := time.Now()
	entries := a.gatherStatus(context.Background(), c, conf, now)
	lines := []string{}
	table := [][]string{{"Tool", "Account", "Health", "Login", "Cooldown", "Domain", "Note"}}
	code := 0
	for _, r := range entries {
		login := "unknown"
		if r.LoginOK != nil {
			login = "signed-out"
			if *r.LoginOK {
				login = "signed-in"
			}
		}
		diagnostic := "-"
		if r.Error != nil {
			code, diagnostic = 1, *r.Error
		}
		cooldown := a.cooldownColumn(r.statusRow, now)
		domain := "-"
		if r.EmailDomain != nil {
			domain = *r.EmailDomain
		}
		table = append(table, []string{r.Tool, r.Profile, r.describe(now), login, strings.TrimPrefix(cooldown, "cooldown "), domain, diagnostic})
		lines = append(lines, r.Tool+"\t"+r.Profile+"\t"+login+"\t"+diagnostic+"\t"+cooldown+"\tdomain="+domainText(r.EmailDomain)+"\thealth="+r.Health)
	}
	if !c.JSON && !c.Plain {
		lines = alignedTable(table)
	}
	if e := a.emit(c, map[string]any{"accounts": entries, "notice": "Login status does not imply usable credits."}, lines); e != 0 {
		return e
	}
	return code
}

func statusContract() map[string]any {
	return map[string]any{
		"health":        "ok|cooldown|out_of_credits|signed_out|unknown; ok needs a quota reading below usage_exhausted_pct",
		"health_reason": "rate_limit|usage_limit|manual|out_of_credits|cooldown|null",
		"health_until":  "RFC3339 Australia/Sydney|null",
		"quota":         "read concurrently from the same read-only sources and caches as sb usage, only for signed-in accounts",
	}
}
