package usage

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestCodexBlocked(t *testing.T) {
	// Shaped like account/rateLimits/read; values are invented.
	reply := func(allowed, credits, reached, spend string, weekly int) string {
		b, _ := json.Marshal(weekly)
		return `{"ordinaryUsageAllowed":` + allowed + `,"rateLimits":{"primary":{"usedPercent":7,"windowDurationMins":300,"resetsAt":1797177154},"secondary":{"usedPercent":` + string(b) + `,"windowDurationMins":10080,"resetsAt":1797666557},"credits":{"hasCredits":` + credits + `,"unlimited":false,"balance":null},"rateLimitReachedType":` + reached + `,"spendControlReached":` + spend + `}}`
	}
	for name, c := range map[string]struct{ body, want string }{
		"healthy without credits":  {reply("true", "false", "null", "false", 30), ""},
		"owner credits depleted":   {reply("false", "false", `"workspace_owner_credits_depleted"`, "false", 30), BlockedCredits},
		"spend control":            {reply("true", "false", "null", "true", 30), BlockedCredits},
		"not allowed":              {reply("false", "false", "null", "false", 30), BlockedCredits},
		"not allowed, window full": {reply("false", "false", "null", "false", 100), BlockedUsage},
		"rate limit":               {reply("false", "false", `"rate_limit_reached"`, "false", 30), BlockedRate},
		"member usage limit":       {reply("false", "false", `"workspace_member_usage_limit_reached"`, "false", 30), BlockedUsage},
		"credits keep it running":  {reply("false", "true", "null", "false", 100), ""},
		"older reply":              {`{"rateLimits":{}}`, ""},
		"unknown label":            {reply("true", "false", `"something_new"`, "false", 30), ""},
	} {
		source := Codex{Runner: readFunc(func(context.Context, Operation, []string) ([]byte, error) { return []byte(c.body), nil })}
		d, err := source.Read(context.Background(), "codex", "work")
		if err != nil || d.Blocked != c.want {
			t.Errorf("%s: blocked %q want %q (%v)", name, d.Blocked, c.want, err)
		}
	}
}

// Line shapes copied from the real /usage reply of Claude Code 2.1.346, with
// invented values: the all-models line carries an extra "day N of M" segment.
func TestClaudeWeeklyResetBehindExtraSegment(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	reply := `{"type":"result","subtype":"success","is_error":false,"num_turns":0,"result":"Current week (all models): 41% used · day 5 of 7 · resets Dec 16, 10am (Australia/Sydney)\nCurrent week (Fable): 0% used · resets Dec 16, 10am (Australia/Sydney)"}`
	var v struct {
		Result string `json:"result"`
	}
	if err := json.Unmarshal([]byte(reply), &v); err != nil {
		t.Fatal(err)
	}
	d, err := ParseClaudeUsage(v.Result, now)
	if err != nil || d.WeeklyReset == nil || *d.WeeklyReset != "2026-12-16T10:00:00+11:00" || *d.Weekly != 41 || d.Extra["fable_weekly_resets_at"] != "2026-12-16T10:00:00+11:00" {
		t.Fatalf("%+v %v", d, err)
	}
	d, err = ParseClaudeUsage("Current session: 3% used · hour 1 of 5 · resets 11:30pm (Australia/Sydney)\nCurrent week (all models): 1% used · day 1 of 7", now)
	if err != nil || d.WeeklyReset != nil || d.FiveReset == nil {
		t.Fatalf("%+v %v", d, err)
	}
}
