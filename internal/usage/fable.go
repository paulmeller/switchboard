package usage

import (
	"strings"
	"time"
)

// Row.Extra keys of Claude's separate Fable weekly window.
const (
	fableUsed  = "fable_weekly_used_pct"
	fableReset = "fable_weekly_resets_at"
)

// FableModel reports whether the model draws on Claude's separate Fable weekly
// pool instead of the all-models one.
func FableModel(tool, model string) bool {
	return tool == "claude" && strings.Contains(strings.ToLower(model), "fable")
}

// Fable returns the row's Fable weekly window, nil when unknown.
func (r Row) Fable() (used *float64, reset *string) {
	v, ok := r.Extra[fableUsed].(float64)
	if !ok {
		return nil, nil
	}
	if v, ok = validPct(&v); !ok {
		return nil, nil
	}
	if at, ok := r.Extra[fableReset].(string); ok {
		if _, err := time.Parse(time.RFC3339, at); err == nil {
			reset = &at
		}
	}
	return &v, reset
}

// SetFable stores a Fable window read back from a cache.
func (r *Row) SetFable(used *float64, reset *string) {
	if used == nil {
		return
	}
	if r.Extra == nil {
		r.Extra = map[string]any{}
	}
	r.Extra[fableUsed] = *used
	if reset != nil {
		r.Extra[fableReset] = *reset
	}
}

// FablePool returns the row as a Fable run sees it: the Fable week replaces the
// all-models week. The five-hour window is shared by every model, so it still
// counts, but on its own it does not make an unread Fable pool known.
func (r Row) FablePool() Row {
	r.WeeklyUsedPct, r.WeeklyResetsAt = r.Fable()
	if r.WeeklyUsedPct == nil {
		r.FiveHourUsedPct, r.FiveHourResetsAt = nil, nil
	}
	return r
}
