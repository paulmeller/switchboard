package cmd

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

const statusCacheFile = "status-cache.json"

// statusQuota is the normalized quota reading of one account.
type statusQuota struct {
	Weekly      *float64 `json:"weekly_used_pct"`
	WeeklyReset *string  `json:"weekly_resets_at"`
	Five        *float64 `json:"five_hour_used_pct"`
	FiveReset   *string  `json:"five_hour_resets_at"`
	Blocked     *string  `json:"blocked_reason"`
	CheckedAt   *string  `json:"quota_checked_at"`
}

// statusProbe is everything a live status read learns about one account. It is
// also the cache format: cooldowns and health are always worked out afresh.
type statusProbe struct {
	Account     string      `json:"account"`
	LoginOK     *bool       `json:"login_ok"`
	EmailDomain *string     `json:"email_domain"`
	Error       *string     `json:"error"`
	Quota       statusQuota `json:"quota"`
}

type statusSnapshot struct {
	CheckedAt time.Time     `json:"checked_at"`
	Accounts  []statusProbe `json:"accounts"`
}

// probeStatus reads logins and quota live. Signed-out accounts are not asked
// for quota.
func (a *App) probeStatus(ctx context.Context, c CLI, conf config.Config, refresh bool) statusSnapshot {
	now := time.Now()
	statuses := a.probeConcurrently(ctx, conf.Registry)
	needed := []usage.Row{}
	for _, row := range usage.Rows(conf.Registry) {
		for _, st := range statuses {
			if st.Tool == row.Tool && st.Profile == row.Profile && st.LoginOK != nil && *st.LoginOK {
				needed = append(needed, row)
			}
		}
	}
	rows := readUsage(ctx, a.healthSource(c, conf, refresh), needed, now)
	snapshot := statusSnapshot{CheckedAt: now}
	for _, st := range statuses {
		probe := statusProbe{Account: st.ID(), LoginOK: st.LoginOK, EmailDomain: st.EmailDomain, Error: st.Error}
		for _, r := range rows {
			if r.Tool == st.Tool && r.Profile == st.Profile && (r.WeeklyUsedPct != nil || r.FiveHourUsedPct != nil || r.BlockedReason != nil) {
				at := r.CheckedAt
				probe.Quota = statusQuota{r.WeeklyUsedPct, r.WeeklyResetsAt, r.FiveHourUsedPct, r.FiveHourResetsAt, r.BlockedReason, &at}
			}
		}
		snapshot.Accounts = append(snapshot.Accounts, probe)
	}
	if !c.DryRun {
		path := filepath.Join(a.stateDir(), "usage-last-good.json")
		history := usage.LoadHistory(path)
		history.Add(rows, now)
		if len(history) > 0 {
			history.Save(path)
		}
	}
	return snapshot
}

// statusSnapshot returns the cached report while it is younger than the TTL and
// still describes the configured accounts, else probes live.
func (a *App) statusSnapshot(ctx context.Context, c CLI, conf config.Config, refresh bool) (statusSnapshot, bool) {
	ttl, _ := time.ParseDuration(conf.StatusCacheTTL) // validated by config.Load
	path := filepath.Join(a.stateDir(), statusCacheFile)
	if !refresh && ttl > 0 {
		if s, ok := loadStatusCache(path, conf.Registry, ttl, time.Now()); ok {
			return s, true
		}
	}
	s := a.probeStatus(ctx, c, conf, refresh)
	// A timeout is likely to pass, so it is not remembered.
	for _, p := range s.Accounts {
		if p.Error != nil && *p.Error == "status timed out" {
			return s, false
		}
	}
	if !c.DryRun && ttl > 0 {
		_ = state.SaveJSON(path, s) // best effort
	}
	return s, false
}

func loadStatusCache(path string, reg provider.Registry, ttl time.Duration, now time.Time) (statusSnapshot, bool) {
	var s statusSnapshot
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<18 {
		return s, false
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &s) != nil {
		return s, false
	}
	if age := now.Sub(s.CheckedAt); age < 0 || age >= ttl || len(s.Accounts) != len(reg) {
		return s, false
	}
	for i, p := range s.Accounts {
		if p.Account != reg[i].ID() || !p.Quota.current(now) {
			return s, false
		}
	}
	return s, true
}

// current rejects invalid values and readings of a window that has since reset.
func (q statusQuota) current(now time.Time) bool {
	for _, v := range []*float64{q.Weekly, q.Five} {
		if v != nil && (math.IsNaN(*v) || *v < 0 || *v > 100) {
			return false
		}
	}
	for _, v := range []*string{q.WeeklyReset, q.FiveReset} {
		if v != nil {
			if at, err := time.Parse(time.RFC3339, *v); err != nil || !at.After(now) {
				return false
			}
		}
	}
	return true
}
