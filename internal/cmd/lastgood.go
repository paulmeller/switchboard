package cmd

import (
	"time"

	"switchboard/internal/usage"
)

func restoreLastGood(rows []usage.Row, path string, dry bool) {
	h := usage.LoadHistory(path)
	for i := range rows {
		r := &rows[i]
		if r.Tool == "grok" {
			continue
		}
		samples := h[r.Tool+"/"+r.Profile]
		if r.Error != nil && r.WeeklyUsedPct == nil && r.FiveHourUsedPct == nil && len(samples) > 0 {
			v := samples[len(samples)-1]
			if _, err := time.Parse(time.RFC3339, v.At); err == nil && (v.Weekly != nil || v.Five != nil) {
				r.WeeklyUsedPct, r.WeeklyResetsAt, r.FiveHourUsedPct, r.FiveHourResetsAt = v.Weekly, v.WeeklyReset, v.Five, v.FiveReset
				r.Stale = true
				r.LastGoodAt = &v.At
			}
		}
	}
	if !dry {
		h.Add(rows, time.Now())
		h.Save(path)
	}
}
