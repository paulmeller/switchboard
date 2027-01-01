package picker

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"time"

	"switchboard/internal/state"
	"switchboard/internal/usage"
)

type cachedRow struct {
	Tool        string    `json:"tool"`
	Profile     string    `json:"profile"`
	At          time.Time `json:"at"`
	Weekly      *float64  `json:"weekly_used_pct"`
	WeeklyReset *string   `json:"weekly_resets_at"`
	Five        *float64  `json:"five_hour_used_pct"`
	FiveReset   *string   `json:"five_hour_resets_at"`
	Blocked     *string   `json:"blocked_reason,omitempty"`
	Fable       *float64  `json:"fable_weekly_used_pct,omitempty"`
	FableReset  *string   `json:"fable_weekly_resets_at,omitempty"`
}

// Cached collects only needed rows. Failed fetches may use entries up to TTL+5m old.
// Persistence is best effort; dry selections pass write=false. needKnown
// (--stop-at) reads again instead of reusing a fresh entry with no quota in it.
func Cached(ctx context.Context, source usage.Source, path string, rows []usage.Row, ttl, timeout time.Duration, now time.Time, write, needKnown bool) []usage.Row {
	entries := []cachedRow{}
	if b, e := os.ReadFile(path); e == nil {
		if json.Unmarshal(b, &entries) != nil {
			entries = nil
		}
	}
	out := []usage.Row{}
	live := []usage.Row{}
	for _, r := range rows {
		var old *cachedRow
		for i := range entries {
			e := &entries[i]
			if e.Tool == r.Tool && e.Profile == r.Profile && !e.At.After(now) && validCache(*e) {
				old = e
				break
			}
		}
		apply := func(e cachedRow) usage.Row {
			r.WeeklyUsedPct = e.Weekly
			r.WeeklyResetsAt = e.WeeklyReset
			r.FiveHourUsedPct = e.Five
			r.FiveHourResetsAt = e.FiveReset
			r.BlockedReason = e.Blocked
			r.SetFable(e.Fable, e.FableReset)
			r.CheckedAt = e.At.UTC().Format(time.RFC3339)
			return r
		}
		if old != nil && now.Sub(old.At) < ttl && (!needKnown || old.Weekly != nil || old.Five != nil || old.Blocked != nil) {
			out = append(out, apply(*old))
			continue
		}
		report, code := usage.CollectRows(ctx, source, timeout, now, []usage.Row{r})
		fetched := report.Accounts[0]
		if code != 0 && old != nil && now.Sub(old.At) <= ttl+5*time.Minute {
			out = append(out, apply(*old))
			continue
		}
		out = append(out, fetched)
		if code == 0 {
			live = append(live, fetched)
			fable, fableReset := fetched.Fable()
			e := cachedRow{r.Tool, r.Profile, now, fetched.WeeklyUsedPct, fetched.WeeklyResetsAt, fetched.FiveHourUsedPct, fetched.FiveHourResetsAt, fetched.BlockedReason, fable, fableReset}
			if old != nil {
				*old = e
			} else {
				entries = append(entries, e)
			}
		}
	}
	if write {
		_ = state.SaveJSON(path, entries)
		historyPath := filepath.Join(filepath.Dir(path), "usage-last-good.json")
		history := usage.LoadHistory(historyPath)
		history.Add(live, now)
		history.Save(historyPath)
	}
	return out
}

// Fresh returns an account's cached usage row if it is younger than ttl.
func Fresh(path, tool, profile string, ttl time.Duration, now time.Time) (usage.Row, bool) {
	entries := []cachedRow{}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &entries) != nil {
		return usage.Row{}, false
	}
	for _, e := range entries {
		if e.Tool == tool && e.Profile == profile && !e.At.After(now) && now.Sub(e.At) < ttl && validCache(e) {
			return usage.Row{Tool: tool, Profile: profile, WeeklyUsedPct: e.Weekly, WeeklyResetsAt: e.WeeklyReset, FiveHourUsedPct: e.Five, FiveHourResetsAt: e.FiveReset, BlockedReason: e.Blocked}, true
		}
	}
	return usage.Row{}, false
}

func validCache(e cachedRow) bool {
	for _, v := range []*float64{e.Weekly, e.Five, e.Fable} {
		if v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 || *v > 100) {
			return false
		}
	}
	for _, v := range []*string{e.WeeklyReset, e.FiveReset, e.FableReset} {
		if v != nil {
			if _, err := time.Parse(time.RFC3339, *v); err != nil {
				return false
			}
		}
	}
	if e.Blocked != nil {
		switch *e.Blocked {
		case usage.BlockedCredits, usage.BlockedUsage, usage.BlockedRate:
		default:
			return false
		}
	}
	return !e.At.IsZero()
}
