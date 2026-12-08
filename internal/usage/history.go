package usage

import (
	"encoding/json"
	"os"
	"sort"
	"time"

	"switchboard/internal/state"
)

// Sample contains only normalized window readings.
type Sample struct {
	Weekly      *float64 `json:"weekly_used_pct"`
	WeeklyReset *string  `json:"weekly_resets_at"`
	Five        *float64 `json:"five_hour_used_pct"`
	FiveReset   *string  `json:"five_hour_resets_at"`
	At          string   `json:"checked_at"`
}
type History map[string][]Sample

func LoadHistory(path string) History {
	h := History{}
	b, err := os.ReadFile(path)
	if err != nil {
		return h
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return h
	}
	for k, v := range raw {
		var samples []Sample
		if json.Unmarshal(v, &samples) == nil {
			h[k] = samples
			continue
		}
		var old Sample
		if json.Unmarshal(v, &old) == nil {
			h[k] = []Sample{old}
		}
	}
	return h
}

func (h History) Add(rows []Row, now time.Time) {
	for key, samples := range h {
		valid := samples[:0]
		for _, s := range samples {
			t, err := time.Parse(time.RFC3339, s.At)
			if err == nil && !t.After(now) && now.Sub(t) <= 24*time.Hour {
				valid = append(valid, s)
			}
		}
		sort.SliceStable(valid, func(i, j int) bool { return valid[i].At < valid[j].At })
		if len(valid) > 288 {
			valid = valid[len(valid)-288:]
		}
		h[key] = valid
	}
	for _, r := range rows {
		if r.Tool == "grok" || r.Error != nil || r.Stale || r.Extra["cache_age_seconds"] != nil || (r.WeeklyUsedPct == nil && r.FiveHourUsedPct == nil) {
			continue
		}
		at, err := time.Parse(time.RFC3339, r.CheckedAt)
		if err != nil || at.After(now) || now.Sub(at) > 24*time.Hour {
			continue
		}
		key := r.Tool + "/" + r.Profile
		old := h[key]
		if len(old) > 0 {
			last, _ := time.Parse(time.RFC3339, old[len(old)-1].At)
			if at.Sub(last) < time.Minute {
				continue
			}
		}
		h[key] = append(old, Sample{r.WeeklyUsedPct, r.WeeklyResetsAt, r.FiveHourUsedPct, r.FiveHourResetsAt, r.CheckedAt})
		if len(h[key]) > 288 {
			h[key] = h[key][len(h[key])-288:]
		}
	}
}
func (h History) Save(path string) { _ = state.SaveJSON(path, h) }

// Burn returns the rate for the current binding window and its estimated stop.
func (h History) Burn(r Row, now time.Time, cap float64) (*float64, *string, *time.Time) {
	if r.Tool == "grok" {
		return nil, nil, nil
	}
	used, reset, window := r.WeeklyUsedPct, r.WeeklyResetsAt, "weekly"
	if r.FiveHourUsedPct != nil && (used == nil || *r.FiveHourUsedPct > *used || (*r.FiveHourUsedPct == *used && earlier(r.FiveHourResetsAt, reset))) {
		used, reset, window = r.FiveHourUsedPct, r.FiveHourResetsAt, "five_hour"
	}
	if used == nil {
		return nil, nil, nil
	}
	var stop *time.Time
	if *used >= cap {
		t := now
		stop = &t
	}
	samples := h[r.Tool+"/"+r.Profile]
	var first, prev *Sample
	var firstValue, prevValue float64
	for i := range samples {
		s := &samples[i]
		t, err := time.Parse(time.RFC3339, s.At)
		if err != nil || t.After(now) || now.Sub(t) > time.Hour {
			continue
		}
		v, sr := s.Weekly, s.WeeklyReset
		if window == "five_hour" {
			v, sr = s.Five, s.FiveReset
		}
		if v == nil {
			continue
		}
		same := func(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
		if !same(sr, reset) {
			first = nil
			prev = nil
			continue
		}
		if prev != nil && *v < prevValue {
			first = nil
		}
		if first == nil {
			first = s
			firstValue = *v
		}
		prev = s
		prevValue = *v
	}
	if first == nil || prev == nil {
		return nil, nil, stop
	}
	start, _ := time.Parse(time.RFC3339, first.At)
	end, _ := time.Parse(time.RFC3339, prev.At)
	if end.Sub(start) < 5*time.Minute {
		return nil, nil, stop
	}
	rate := (prevValue - firstValue) / end.Sub(start).Hours()
	if stop == nil && rate > 0 {
		t := now.Add(time.Duration((cap - *used) / rate * float64(time.Hour)))
		if reset == nil {
			stop = &t
		} else if rt, err := time.Parse(time.RFC3339, *reset); err == nil && !t.After(rt) {
			stop = &t
		}
	}
	return &rate, &window, stop
}

func earlier(a, b *string) bool {
	if a == nil {
		return false
	}
	x, e := time.Parse(time.RFC3339, *a)
	if e != nil {
		return false
	}
	if b == nil {
		return true
	}
	y, e := time.Parse(time.RFC3339, *b)
	return e != nil || x.Before(y)
}
