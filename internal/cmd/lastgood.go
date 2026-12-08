package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"switchboard/internal/state"
	"switchboard/internal/usage"
)

// lastGood stores only normalized window values, never subprocess responses.
type lastGood struct {
	Weekly      *float64 `json:"weekly_used_pct"`
	WeeklyReset *string  `json:"weekly_resets_at"`
	Five        *float64 `json:"five_hour_used_pct"`
	FiveReset   *string  `json:"five_hour_resets_at"`
	At          string   `json:"checked_at"`
}

func restoreLastGood(rows []usage.Row, path string, dry bool) {
	cache := map[string]lastGood{}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &cache)
	}
	changed := false
	for i := range rows {
		r := &rows[i]
		if r.Tool == "grok" {
			continue
		}
		key := r.Tool + "/" + r.Profile
		if r.Error == nil && (r.WeeklyUsedPct != nil || r.FiveHourUsedPct != nil) {
			cache[key] = lastGood{r.WeeklyUsedPct, r.WeeklyResetsAt, r.FiveHourUsedPct, r.FiveHourResetsAt, r.CheckedAt}
			changed = true
		} else if r.Error != nil && r.WeeklyUsedPct == nil && r.FiveHourUsedPct == nil {
			if v, ok := cache[key]; ok {
				if _, err := time.Parse(time.RFC3339, v.At); err == nil && (v.Weekly != nil || v.Five != nil) {
					r.WeeklyUsedPct, r.WeeklyResetsAt, r.FiveHourUsedPct, r.FiveHourResetsAt = v.Weekly, v.WeeklyReset, v.Five, v.FiveReset
					r.Stale = true
					r.LastGoodAt = &v.At
				}
			}
		}
	}
	if changed && !dry {
		_ = state.SaveJSON(filepath.Clean(path), cache)
	}
}
