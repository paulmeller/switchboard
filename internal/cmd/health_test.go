package cmd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"switchboard/internal/state"
	"switchboard/internal/usage"
)

// By default every family, Codex included, fails over within itself.
func TestDefaultCodexFailover(t *testing.T) {
	a, _ := routeApp(t, "", usage.Unsupported{}, "codex/work")
	// An empty config: no [handoff] table at all.
	a.Env = []string{writeConfig(t, ""), "SB_CLASSIFIER_PROVIDER=off"}
	picks(t, a, "codex/personal", "fix bug")
	picks(t, a, "codex/personal", "codex")
}

func TestLimitFailoverAndPins(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		code       int
		runs, says string
	}{
		{"unpinned codex hops", []string{"codex", "exec", "p"}, 0, "codex/work codex/personal", "sb: handoff 1/2 codex/work -> codex/personal"},
		{"profile pin", []string{"codex", "work", "exec", "p"}, 1, "codex/work", "sb: codex/work is pinned; not failing over"},
		{"account pin", []string{"--account", "codex/work", "codex", "exec", "p"}, 1, "codex/work", "sb: codex/work is pinned; not failing over"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The rig opts out unless told otherwise, so name the default.
			rig := newHandoffRig(t, "[handoff]\ncodex_account_hop = true", "codex/work")
			rig.exec(tc.code, tc.runs, tc.args...)
			rig.says(tc.says)
			if until, _ := rig.cooldown("codex/work"); until.IsZero() {
				t.Fatal("no cooldown")
			}
		})
	}
}

func TestOnlyLimitText(t *testing.T) {
	for _, tc := range []struct {
		stdout string
		want   bool
	}{
		{"", true},
		{claudeLimit + "\n", true},
		{"partial answer\n" + claudeLimit, false},
		{`{"type":"result","is_error":true,"result":"You've hit your limit"}`, false},
	} {
		if got := onlyLimitText("claude", []byte(tc.stdout)); got != tc.want {
			t.Errorf("%q: %t", tc.stdout, got)
		}
	}
}

func TestOutOfCreditsCooldownDefault(t *testing.T) {
	r := newLimitRig(t, "", "FAKE_STDERR=ERROR: Your workspace is out of credits. Add credits to continue.", "FAKE_EXIT=1")
	r.run("codex", "work", "exec", "p")
	until, why := r.cooldown("codex/work")
	if !about(until, 6*time.Hour) || why.Kind != "out_of_credits" || why.Source != "default" {
		t.Fatal(until, why, r.diag.String())
	}
	if !strings.Contains(r.diag.String(), "codex/work is out of credits; cooldown until") {
		t.Fatal(r.diag.String())
	}
}

type healthSource struct{}

func (healthSource) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	used, full := 10.0, 100.0
	reset := time.Now().Add(3 * time.Hour).Format(time.RFC3339)
	d := usage.Data{Source: "fake", ObservedAt: time.Now(), Weekly: &used}
	switch tool + "/" + profile {
	case "codex/work":
		d.Blocked = usage.BlockedCredits
	case "codex/personal":
		d.Five, d.FiveReset = &full, &reset
	case "claude/work", "claude/personal", "grok/cli":
	default:
		return (usage.Unsupported{}).Read(ctx, tool, profile)
	}
	return d, nil
}

func TestStatusHealth(t *testing.T) {
	r := newLimitRig(t, "")
	r.app.UsageSource = healthSource{}
	if err := state.Save(r.statePath(), state.State{"claude/personal": time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if r.run("--json", "status") != 0 {
		t.Fatal(r.diag.String())
	}
	var doc struct {
		Accounts []struct {
			Tool    string  `json:"tool"`
			Profile string  `json:"profile"`
			Health  string  `json:"health"`
			Reason  *string `json:"health_reason"`
			Until   *string `json:"health_until"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"claude/work": "ok", "claude/personal": "cooldown", "codex/work": "out_of_credits",
		"codex/personal": "cooldown", "agy/personal": "unknown", "grok/cli": "ok",
	}
	for _, v := range doc.Accounts {
		id := v.Tool + "/" + v.Profile
		if v.Health != want[id] {
			t.Errorf("%s health %q want %q", id, v.Health, want[id])
		}
		if id == "codex/personal" && (v.Reason == nil || *v.Reason != "usage_limit" || v.Until == nil) {
			t.Error("full window needs a reason and reset", v)
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Fatal("missing rows", want)
	}
	if r.run("status") != 0 || !strings.Contains(r.out.String(), "out of credits") || !strings.Contains(r.out.String(), "cooldown (usage limit) until") {
		t.Fatal(r.out.String())
	}
	// A blocked account is not picked, although its window has room.
	if r.run("--dry-run", "codex") != 3 {
		t.Fatal("blocked or full accounts picked", r.out.String())
	}
	if r.run("usage") == 2 || !strings.Contains(r.out.String(), "out of credits") {
		t.Fatal(r.out.String())
	}
}

func TestStatusSignedOutReadsNoUsage(t *testing.T) {
	r := newLimitRig(t, "")
	r.app.Probe = &fakeProbe{signed: false}
	r.app.UsageSource = forbiddenUsage{t}
	if r.run("--plain", "status") != 0 || !strings.Contains(r.out.String(), "health=signed_out") {
		t.Fatal(r.out.String())
	}
}

// claude -p prints its limit on stdout; that alone must not block failover.
func TestFamilyFailoverAfterStdoutLimit(t *testing.T) {
	for _, tc := range []struct {
		stdout string
		says   string
	}{
		{claudeLimit, "sb: handoff 1/2 claude/work -> claude/personal (usage_limit)"},
		{`{"type":"result","is_error":true,"result":"You've hit your limit"}`, "sb: not retrying: the run already wrote output"},
	} {
		r := newLimitRig(t, "", "FAKE_STDOUT="+tc.stdout, "FAKE_EXIT=1", "CLAUDE_OAUTH_TOKEN_2=fixture")
		if r.run("claude", "--", "-p", "x") != 1 || !strings.Contains(r.diag.String(), tc.says) {
			t.Fatal(r.diag.String())
		}
	}
}
