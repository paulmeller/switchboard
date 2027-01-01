package cmd

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/picker"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

var launchCommands = []string{"claude", "codex", "agy", "grok", "run", "exec", "headless", "council", "critic"}

// parsePercent accepts "97" or "97%" in (0, 100].
func parsePercent(s string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
	return v, err == nil && !math.IsNaN(v) && v > 0 && v <= 100
}

// checkLaunchFlags validates --stop-at and --tag before anything happens.
func checkLaunchFlags(c CLI, command string) string {
	if c.StopAt == "" && c.Tag == "" {
		return ""
	}
	if !slices.Contains(launchCommands, command) {
		return "--stop-at and --tag apply only to launches: sb claude|codex|agy|grok|run|exec|headless|council|critic"
	}
	if _, ok := parsePercent(c.StopAt); c.StopAt != "" && !ok {
		return "--stop-at must be a percentage above 0 and at most 100 (97 or 97%)"
	}
	if c.Tag != "" && !tagName.MatchString(c.Tag) {
		return "--tag must be 1..64 letters, digits, dot, colon, underscore or hyphen, starting with a letter or digit"
	}
	return ""
}

// stopAtPreview explains a refusal that a real run might not repeat.
const stopAtPreview = "--stop-at: this preview reads usage only from local caches (sb status --refresh updates them); a real run reads it live"

// stopAt is the validated --stop-at threshold, or nil.
func stopAt(c CLI) *float64 {
	if v, ok := parsePercent(c.StopAt); ok {
		return &v
	}
	return nil
}

// stopAtPinned checks a pinned account, which selection otherwise never reads.
// It returns the refusal, or "" to proceed. Unknown usage is refused, and
// unknown reports that this was the reason.
func (a *App) stopAtPinned(c CLI, conf config.Config, pick provider.Account) (msg string, unknown bool) {
	if conf.StopAt == nil {
		return "", false
	}
	return stopAtRefusal(conf, pick, a.pinnedUsage(c, conf, pick))
}

// pinnedUsage reads the pinned account's usage; an unread row is all unknown.
func (a *App) pinnedUsage(c CLI, conf config.Config, pick provider.Account) usage.Row {
	yes := true
	statuses := []provider.Status{{Account: pick, LoginOK: &yes}}
	path := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	rows := a.selectionUsage(context.Background(), c, conf, statuses, state.State{}, path, time.Now())
	for _, row := range rows {
		if row.Tool == pick.Tool && row.Profile == pick.Profile {
			return row
		}
	}
	return usage.Row{}
}

// stopAtRefusal applies --stop-at to one pinned account's reading.
func stopAtRefusal(conf config.Config, pick provider.Account, row usage.Row) (msg string, unknown bool) {
	if conf.StopAt == nil {
		return "", false
	}
	used, known := bindingUsed(row)
	switch {
	case !known:
		return fmt.Sprintf("--stop-at %g%%: pinned account %s: usage unknown", *conf.StopAt, pick.ID()), true
	case used >= *conf.StopAt:
		return fmt.Sprintf("--stop-at %g%%: pinned account %s is at %g%%", *conf.StopAt, pick.ID(), used), false
	}
	return "", false
}

// bindingUsed is the higher known window; a blocked account counts as full.
func bindingUsed(row usage.Row) (float64, bool) {
	if row.BlockedReason != nil {
		return 100, true
	}
	used, known := 0.0, false
	for _, v := range []*float64{row.WeeklyUsedPct, row.FiveHourUsedPct} {
		if v != nil {
			used, known = max(used, *v), true
		}
	}
	return used, known
}

// excludedByStopAt lists "account at N%" or "account: usage unknown" for the
// candidates in families that --stop-at excludes.
func excludedByStopAt(conf config.Config, candidates []picker.Candidate, families []string) []string {
	out := []string{}
	for _, v := range candidates {
		family, _, _ := strings.Cut(v.Account, "/")
		if !slices.Contains(families, family) || v.Login == nil || !*v.Login || v.Cooldown {
			continue
		}
		used, known := bindingUsed(usage.Row{WeeklyUsedPct: v.Weekly, FiveHourUsedPct: v.Five, BlockedReason: v.Blocked})
		switch {
		case known && used >= *conf.StopAt:
			out = append(out, fmt.Sprintf("%s at %g%%", v.Account, used))
		case v.Skipped != nil && *v.Skipped == picker.SkipUnknownUsage:
			out = append(out, v.Account+": usage unknown")
		}
	}
	return out
}

// refusedUnknown reports that --stop-at excluded at least one candidate in
// families only because its usage is unknown, so a later read may admit it.
func refusedUnknown(conf config.Config, candidates []picker.Candidate, families []string) bool {
	return conf.StopAt != nil && slices.ContainsFunc(candidates, func(v picker.Candidate) bool {
		family, _, _ := strings.Cut(v.Account, "/")
		return slices.Contains(families, family) && v.Skipped != nil && *v.Skipped == picker.SkipUnknownUsage
	})
}

// stopAtNote explains an exit 3 under --stop-at.
func stopAtNote(conf config.Config, candidates []picker.Candidate, families []string) string {
	if conf.StopAt == nil {
		return ""
	}
	excluded := excludedByStopAt(conf, candidates, families)
	if len(excluded) == 0 {
		return ""
	}
	return fmt.Sprintf(" (--stop-at %g%%: %s)", *conf.StopAt, strings.Join(excluded, ", "))
}

// reportStopAt says what --stop-at skipped, in every family selection
// considered.
func (a *App) reportStopAt(conf config.Config, candidates []picker.Candidate, families []string) {
	if conf.StopAt == nil {
		return
	}
	for _, note := range excludedByStopAt(conf, candidates, families) {
		a.diagnostic(fmt.Sprintf("--stop-at %g%%: skipping %s", *conf.StopAt, note))
	}
}

// stateDir holds sb's local state files.
func (a *App) stateDir() string {
	return filepath.Dir(state.Path(a.Home, a.value("XDG_STATE_HOME")))
}

func guardrailsContract() map[string]any {
	return map[string]any{
		"request_id":   "with exec --client-request-id, a --stop-at refusal before any launch with at least one account's usage unknown is not replayed: the same ID reads usage again. That retry needs --stop-at at or below the refused cap (a lower one becomes the new cap), else exit 2 with the record unchanged; MCP sb_exec cannot pass a cap, so it cannot retry it. An unlaunched record with no stored cap is exit 2: use a new ID",
		"stop_at_read": "--stop-at selection allows each usage read at least the 5s of sb usage (2s otherwise; longer source limits are unchanged) and does not reuse a cached reading with no quota in it",
		"stop_at":      "--stop-at P (0<P<=100, optional %) on claude|codex|agy|grok|run|exec|headless|council|critic: accounts whose binding window is >= P, or whose usage is unknown (neither weekly nor five-hour known), are skipped (pinned accounts are refused), replacing usage_exhausted_pct for the run; exit 3 when none is left",
		"tag":          "--tag NAME on the same launches appends one record per account run to tags.jsonl; no task text, argv or output",
		"by_tag":       "sb usage --by-tag [--json]: {schema_version, checked_at, by_tag:[{tag, runs, last_end, accounts:[{account, runs, duration_ms, weekly_delta_pct|null, weekly_measured_runs, five_hour_delta_pct|null, five_hour_measured_runs}]}]}; local state only",
		"watch":        "sb usage --watch [--interval D>=1s] [--count N] [--alert-at P]: one report per interval (one JSON document per line with --json); alerts on stderr once per crossing; SIGINT, SIGTERM and SIGHUP exit 0",
		"models":       "sb models <tool> [profile] [--json]: {account, source: live|static|config, source_detail, authoritative, models:[{id, label?, default, hidden}], error}",
		"model_check":  "--model (-m for codex and grok, codex -c model=) is refused with exit 2 only against an authoritative list; --no-model-check skips",
	}
}
