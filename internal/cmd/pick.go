package cmd

import (
	"context"
	"math"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/picker"
	"switchboard/internal/provider"
	"switchboard/internal/state"
)

// pickAccount uses the launch selection path with all writes disabled.
func (a *App) pickAccount(c CLI) int {
	family := c.Pick.Family
	if family != "claude" && family != "codex" && family != "agy" && family != "grok" {
		return a.fail(2, "invalid family; use claude, codex, agy or grok")
	}
	min := c.Pick.MinHeadroom
	if math.IsNaN(min) || math.IsInf(min, 0) || min < 0 || min > 100 {
		return a.fail(2, "min-headroom must be between 0 and 100")
	}
	conf, err := config.Load(a.configPath(c), "", "")
	if err != nil {
		return a.fail(2, err.Error())
	}
	path := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	cooldown, err := state.Load(path)
	if err != nil {
		return a.fail(2, err.Error())
	}
	ctx, now := context.Background(), time.Now()
	statuses := []provider.Status{}
	for _, st := range a.statuses(ctx, conf.Registry) {
		if st.Tool == family && conf.Registry.Auto(st.Account) {
			statuses = append(statuses, st)
		}
	}
	c.DryRun = true
	rows := a.selectionUsage(ctx, c, conf, statuses, cooldown, path, now)
	choose := func(st []provider.Status) (provider.Account, string, []picker.Candidate) {
		return picker.Pick(conf.Registry, []string{family}, st, cooldown, rows, conf.UsageExhaustedPct, conf.HarvestMinHeadroomPct, conf.HarvestWindowHours, now, conf.Handoff.CodexAccountHop)
	}
	_, _, candidates := choose(statuses)
	if min > 0 {
		for i := range statuses {
			for _, candidate := range candidates {
				if candidate.Account == statuses[i].ID() && (candidate.Headroom == nil || *candidate.Headroom < min) {
					statuses[i].LoginOK = nil
				}
			}
		}
	}
	account, reason, candidates := choose(statuses)
	if !account.Valid() {
		return a.fail(3, "no eligible account in family "+family)
	}
	for _, candidate := range candidates {
		if candidate.Account == account.ID() {
			return a.emit(c, map[string]any{"family": family, "account": account.ID(), "reason": reason, "headroom_pct": candidate.Headroom, "weekly_used_pct": candidate.Weekly, "five_hour_used_pct": candidate.Five}, []string{account.ID()})
		}
	}
	return a.fail(3, "no eligible account in family "+family)
}
