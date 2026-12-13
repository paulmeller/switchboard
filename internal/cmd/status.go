package cmd

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/provider"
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
// source (tests) reads nothing rather than the real CLIs. refresh bypasses the
// Claude and Grok read caches but still renews them.
func (a *App) healthSource(c CLI, conf config.Config, refresh bool) usage.Source {
	if a.UsageSource != nil {
		return a.UsageSource
	}
	if a.Probe != nil {
		return usage.Sources{}
	}
	if refresh {
		conf.ClaudeUsageCacheTTL = "1ns"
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
	statusQuota
	// Remaining is what is left of the binding window.
	Remaining *float64 `json:"remaining_pct"`
	QuotaAge  *int64   `json:"quota_age_seconds"`
}

// statusEntries adds the live cooldowns and derived fields to a snapshot.
func (a *App) statusEntries(snapshot statusSnapshot, exhausted float64, now time.Time) []statusEntry {
	statuses := []provider.Status{}
	for _, p := range snapshot.Accounts {
		account, _ := provider.ParseID(p.Account)
		statuses = append(statuses, provider.Status{Account: account, LoginOK: p.LoginOK, EmailDomain: p.EmailDomain, Error: p.Error})
	}
	cooled, _ := a.withCooldowns(statuses)
	out := []statusEntry{}
	for i, st := range cooled {
		q := snapshot.Accounts[i].Quota
		entry := statusEntry{statusRow: st, statusQuota: q}
		row := usage.Row{WeeklyUsedPct: q.Weekly, WeeklyResetsAt: q.WeeklyReset, FiveHourUsedPct: q.Five, FiveHourResetsAt: q.FiveReset, BlockedReason: q.Blocked}
		entry.health = accountHealth(st, &row, exhausted, now)
		if used, known := bindingUsed(row); known {
			left := math.Round((100-used)*100) / 100
			entry.Remaining = &left
		}
		if q.CheckedAt != nil {
			if at, err := time.Parse(time.RFC3339, *q.CheckedAt); err == nil {
				age := max(0, int64(now.Sub(at).Seconds()))
				entry.QuotaAge = &age
			}
		}
		out = append(out, entry)
	}
	return out
}

func (a *App) statusReport(c CLI) int {
	conf, err := config.Load(a.configPath(c), "", "")
	if err != nil {
		return a.fail(2, err.Error())
	}
	snapshot, cached := a.statusSnapshot(context.Background(), c, conf, c.Status.Refresh)
	now := time.Now()
	entries := a.statusEntries(snapshot, conf.UsageExhaustedPct, now)
	age := int64(0)
	if cached {
		age = int64(now.Sub(snapshot.CheckedAt).Seconds())
	}
	ttl, _ := time.ParseDuration(conf.StatusCacheTTL)
	seconds := func(v *int64) string {
		if v == nil {
			return "-"
		}
		return (time.Duration(*v) * time.Second).String()
	}
	lines := []string{}
	table := [][]string{{"Tool", "Account", "Health", "Left", "Login", "Cooldown", "Age", "Domain", "Note"}}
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
		domain, left := "-", "-"
		if r.EmailDomain != nil {
			domain = *r.EmailDomain
		}
		if r.Remaining != nil {
			left = percent(r.Remaining)
		}
		table = append(table, []string{r.Tool, r.Profile, r.describe(now), left, login, strings.TrimPrefix(cooldown, "cooldown "), seconds(r.QuotaAge), domain, diagnostic})
		lines = append(lines, r.Tool+"\t"+r.Profile+"\t"+login+"\t"+diagnostic+"\t"+cooldown+"\tdomain="+domainText(r.EmailDomain)+"\thealth="+r.Health+"\tleft="+percent(r.Remaining)+fmt.Sprintf("\tcache_age=%ds", age))
	}
	if !c.JSON && !c.Plain {
		lines = alignedTable(table)
		if cached {
			a.diagnostic(fmt.Sprintf("cached %s ago; sb status --refresh probes again", seconds(&age)))
		}
	}
	doc := map[string]any{"accounts": entries, "notice": "Login status does not imply usable credits.", "checked_at": sydneyRFC3339(snapshot.CheckedAt), "cached": cached, "cache_age_seconds": age, "cache_ttl_seconds": int64(ttl.Seconds())}
	if e := a.emit(c, doc, lines); e != 0 {
		return e
	}
	return code
}

func statusContract() map[string]any {
	return map[string]any{
		"health":        "ok|cooldown|out_of_credits|signed_out|unknown; ok needs a quota reading below usage_exhausted_pct",
		"health_reason": "rate_limit|usage_limit|manual|out_of_credits|cooldown|null",
		"health_until":  "RFC3339 Australia/Sydney|null",
		"quota":         "weekly_used_pct, weekly_resets_at, five_hour_used_pct, five_hour_resets_at, blocked_reason, remaining_pct, quota_checked_at, quota_age_seconds; null when unknown; read only for signed-in accounts",
		"cache":         "checked_at, cached, cache_age_seconds, cache_ttl_seconds; status_cache_ttl default 2m (0s disables); --refresh probes live; cooldowns and health are always computed afresh",
	}
}
