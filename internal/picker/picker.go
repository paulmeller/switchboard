// Package picker ranks launch accounts using status, cooldowns and normalized usage.
package picker

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"time"
	_ "time/tzdata"

	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

type Candidate struct {
	Account     string   `json:"account"`
	Login       *bool    `json:"login_ok"`
	Cooldown    bool     `json:"cooldown"`
	Weekly      *float64 `json:"weekly_used_pct"`
	WeeklyReset *string  `json:"weekly_resets_at"`
	Five        *float64 `json:"five_hour_used_pct"`
	FiveReset   *string  `json:"five_hour_resets_at"`
	Exhausted   bool     `json:"exhausted"`
	Headroom    *float64 `json:"headroom"`
	Chosen      bool     `json:"chosen"`
	QuotaPool   *string  `json:"quota_pool,omitempty"`
	// Blocked is the source's own reason the account cannot run.
	Blocked *string `json:"blocked_reason,omitempty"`
	// Skipped explains exclusion from automatic selection by the quota-pool or
	// Codex primary rules.
	Skipped *string `json:"skipped,omitempty"`
	// Pool names the weekly pool judged when it is not the account's main one.
	Pool    string `json:"weekly_pool,omitempty"`
	account provider.Account
	reset   time.Time
}

// Shared quota pools: only the pool representative (first configured member)
// is a candidate, and an exhausted representative is excluded rather than
// replaced by another member, so selection falls through to the next family.
const (
	skipPoolMember    = "shared quota pool; not the pool representative"
	skipPoolExhausted = "shared quota pool exhausted"
)

// SkipUnknownUsage marks an account that needKnown excluded although its usage
// was read.
const SkipUnknownUsage = "usage unknown under --stop-at"

// Codex primary: unless hopping is allowed, a limited primary takes the whole
// family out of automatic selection (https://github.com/openai/codex/issues/20884).
const (
	skipCodexSibling   = "Codex primary limited; other Codex accounts not used (codex_account_hop off)"
	skipCodexExhausted = "Codex primary exhausted (codex_account_hop off)"
)

// holdCodex marks every Codex account that must not stand in for a primary that
// is cooling down or exhausted. A signed-out or unknown-login primary has hit no
// limit, so the other accounts rank as usual.
func holdCodex(reg provider.Registry, candidates []Candidate) {
	primary := reg.CodexPrimary()
	limited := false
	for _, c := range candidates {
		if c.account == primary {
			limited = c.Cooldown || c.Exhausted
		}
	}
	if !limited {
		return
	}
	for i := range candidates {
		c := &candidates[i]
		if c.account.Tool != "codex" {
			continue
		}
		skip := skipCodexSibling
		if c.account == primary {
			// A cooldown already shows in its own field.
			if !c.Exhausted {
				continue
			}
			skip = skipCodexExhausted
		}
		c.Skipped = &skip
	}
}

// Pick returns the best account of the first family in order that has one.
// codexHop lets another Codex account stand in for a limited primary. needKnown
// (--stop-at) excludes accounts with neither usage window known.
func Pick(reg provider.Registry, order []string, statuses []provider.Status, cooldown state.State, rows []usage.Row, cap, minHeadroom, windowHours float64, now time.Time, codexHop, needKnown bool) (provider.Account, string, []Candidate) {
	groups := [][]string{}
	for _, family := range order {
		groups = append(groups, []string{family})
	}
	return pick(reg, groups, statuses, cooldown, rows, cap, minHeadroom, windowHours, now, codexHop, needKnown)
}

// PickAcross ranks the accounts of all families together instead of taking the
// first family that has one. Accounts without known usage are excluded.
func PickAcross(reg provider.Registry, families []string, statuses []provider.Status, cooldown state.State, rows []usage.Row, cap, minHeadroom, windowHours float64, now time.Time, codexHop bool) (provider.Account, string, []Candidate) {
	return pick(reg, [][]string{families}, statuses, cooldown, rows, cap, minHeadroom, windowHours, now, codexHop, true)
}

func pick(reg provider.Registry, groups [][]string, statuses []provider.Status, cooldown state.State, rows []usage.Row, cap, minHeadroom, windowHours float64, now time.Time, codexHop, needKnown bool) (provider.Account, string, []Candidate) {
	candidates := []Candidate{}
	for _, spec := range reg {
		a := spec.Account
		c := Candidate{Account: a.ID(), account: a, Cooldown: !cooldown.Eligible(a, now)}
		if spec.QuotaPool != "" {
			pool := spec.QuotaPool
			c.QuotaPool = &pool
		}
		for _, s := range statuses {
			if s.Account == a {
				c.Login = s.LoginOK
			}
		}
		read := false
		for _, r := range rows {
			if r.Tool == a.Tool && r.Profile == a.Profile {
				read = true
				c.Weekly, c.Five, c.WeeklyReset, c.FiveReset = r.WeeklyUsedPct, r.FiveHourUsedPct, r.WeeklyResetsAt, r.FiveHourResetsAt
				if r.BlockedReason != nil {
					c.Blocked, c.Exhausted = r.BlockedReason, true
				}
			}
		}
		for _, w := range []struct {
			used  *float64
			reset *string
		}{{c.Weekly, c.WeeklyReset}, {c.Five, c.FiveReset}} {
			if w.used != nil {
				h := math.Round((100-*w.used)*100) / 100
				reset := time.Time{}
				if w.reset != nil {
					reset, _ = time.Parse(time.RFC3339, *w.reset)
				}
				// Bind to the highest usage; equal usage binds to the sooner known reset.
				if c.Headroom == nil || h < *c.Headroom || (h == *c.Headroom && !reset.IsZero() && (c.reset.IsZero() || reset.Before(c.reset))) {
					c.Headroom = &h
					c.reset = reset
				}
				if *w.used >= cap {
					c.Exhausted = true
				}
			}
		}
		if !reg.Auto(a) {
			skip := skipPoolMember
			c.Skipped = &skip
		} else if c.QuotaPool != nil && c.Exhausted {
			skip := skipPoolExhausted
			c.Skipped = &skip
		} else if needKnown && read && c.Headroom == nil && c.Blocked == nil && c.Login != nil && *c.Login && !c.Cooldown {
			skip := SkipUnknownUsage
			c.Skipped = &skip
		}
		candidates = append(candidates, c)
	}
	if !codexHop {
		holdCodex(reg, candidates)
	}
	harvest := func(c Candidate) bool {
		return c.Headroom != nil && *c.Headroom > 0 && !c.Exhausted && *c.Headroom >= minHeadroom &&
			windowHours > 0 && c.reset.After(now) && c.reset.Sub(now).Hours() <= windowHours
	}
	for _, families := range groups {
		indexes := []int{}
		for i, c := range candidates {
			if slices.Contains(families, c.account.Tool) && c.Login != nil && *c.Login && !c.Cooldown && !c.Exhausted && c.Skipped == nil && (!needKnown || c.Headroom != nil) {
				indexes = append(indexes, i)
			}
		}
		rank := func(c Candidate) int {
			if c.Headroom == nil {
				return 1
			}
			return 0
		}
		sort.SliceStable(indexes, func(i, j int) bool {
			a, b := candidates[indexes[i]], candidates[indexes[j]]
			if rank(a) != rank(b) {
				return rank(a) < rank(b)
			}
			switch rank(a) {
			case 0:
				if harvest(a) != harvest(b) {
					return harvest(a)
				}
				if harvest(a) {
					return a.reset.Before(b.reset)
				}
				return *a.Headroom > *b.Headroom
			}
			return false
		})
		if len(indexes) == 0 {
			continue
		}
		c := &candidates[indexes[0]]
		c.Chosen = true
		reason := "unknown usage, ranked below known headroom"
		if c.Headroom != nil {
			reason = fmt.Sprintf("most headroom: %g%% left", *c.Headroom)
		}
		if harvest(*c) {
			loc, err := time.LoadLocation("Australia/Sydney")
			if err != nil || loc == nil {
				loc = time.UTC
			}
			reset := c.reset.In(loc).Format("15:04 MST")
			reason = fmt.Sprintf("expiring soon: resets %s, %g%% left", reset, *c.Headroom)
		}
		return c.account, reason, candidates
	}
	return provider.Account{}, "no eligible signed-in account", candidates
}
