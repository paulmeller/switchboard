package usage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"switchboard/internal/provider"
)

const ultraUsage = `You are currently using your subscription to power your Claude Code usage

Current week (all models): 57% used · resets Dec 9, 9:59am (Australia/Sydney)
Current week (Fable): 0% used · resets Dec 9, 10am (Australia/Sydney)

What's contributing to your usage?
Approximate · sessions on this machine only · shares overlap

Last 24h · 76 requests · 6 sessions
  55%  Start fresh when you switch tasks · run /clear
`

var claudeNow = time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC) // noon in Sydney

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestParseClaudeUsageUltra(t *testing.T) {
	d, err := ParseClaudeUsage(ultraUsage, claudeNow)
	if err != nil || *d.Weekly != 57 || str(d.WeeklyReset) != "2026-12-09T09:59:00+11:00" || d.Five != nil || d.FiveReset != nil || !*d.LoginOK || d.Source != claudeUsageSource {
		t.Fatalf("ultra: %+v %v", d, err)
	}
	want := map[string]any{"five_hour_window": "none", "five_hour_note": "no 5-hour limit (Ultra)", "fable_weekly_used_pct": 0.0, "fable_weekly_resets_at": "2026-12-09T10:00:00+11:00"}
	if !reflect.DeepEqual(d.Extra, want) {
		t.Fatalf("extra: %#v", d.Extra)
	}
}

func TestParseClaudeUsageVariants(t *testing.T) {
	for name, tc := range map[string]struct {
		session, reset string
		five           float64
	}{
		"time today":     {"Current session: 12% used · resets 3pm (Australia/Sydney)", "2026-12-08T15:00:00+11:00", 12},
		"time tomorrow":  {"Current session: 12% used · resets 11am (Australia/Sydney)", "2026-12-09T11:00:00+11:00", 12},
		"dated":          {"Current session: 12% used · resets Dec 9, 1:30am (Australia/Sydney)", "2026-12-09T01:30:00+11:00", 12},
		"other zone":     {"Current session: 12% used · resets 3pm (UTC)", "2026-12-09T02:00:00+11:00", 12},
		"odd spacing":    {"   current   SESSION :  12.5 %  used   -   Resets   3:05 PM  ( Australia/Sydney )  \r", "2026-12-08T15:05:00+11:00", 12.5},
		"midnight":       {"Current session: 1% used - resets 12 am (Australia/Sydney)", "2026-12-09T00:00:00+11:00", 1},
		"noon with date": {"Current session: 1% used · resets Dec 10 at 12PM (Australia/Sydney)", "2026-12-10T12:00:00+11:00", 1},
		"unknown zone":   {"Current session: 3% used · resets 3pm (Mars/Base)", "<nil>", 3},
		"no reset":       {"Current session: 0% used", "<nil>", 0},
	} {
		d, err := ParseClaudeUsage(tc.session+"\nCurrent week (all models): 31.25% used · resets Dec 13, 9am (Australia/Sydney)\nCurrent week (Sonnet only): 4% used", claudeNow)
		if err != nil || d.Five == nil || *d.Five != tc.five || str(d.FiveReset) != tc.reset || *d.Weekly != 31.25 || d.Extra["five_hour_window"] != "limited" || d.Extra["five_hour_note"] != nil {
			t.Fatalf("%s: %+v reset=%s %v", name, d, str(d.FiveReset), err)
		}
		if !reflect.DeepEqual(d.Extra["weekly_by_model"], map[string]claudeBucket{"Sonnet only": {Used: 4}}) {
			t.Fatalf("%s: by model %#v", name, d.Extra)
		}
	}
	// An unrecognized session line is unknown, not "no limit".
	d, err := ParseClaudeUsage("Current session: lots\nCurrent week (all models): 1% used", claudeNow)
	if err != nil || d.Five != nil || d.Extra["five_hour_window"] != nil || d.WeeklyReset != nil {
		t.Fatalf("unknown session line: %+v %v", d, err)
	}
}

func TestParseClaudeUsageYear(t *testing.T) {
	for _, tc := range []struct{ now, reset, want string }{
		{"2026-12-30T00:00:00Z", "Jan 2, 9am", "2027-01-02T09:00:00+11:00"},
		{"2027-01-01T00:00:00Z", "Dec 31, 11pm", "2026-12-31T23:00:00+11:00"}, // within the last day
		{"2026-12-08T01:00:00Z", "Dec 1, 9am", "2027-12-01T09:00:00+11:00"},
		{"2026-12-30T00:00:00Z", "Jan 2, 2027, 9am", "2027-01-02T09:00:00+11:00"},
		{"2026-12-08T01:00:00Z", "Feb 30, 9am", "<nil>"},
	} {
		now, _ := time.Parse(time.RFC3339, tc.now)
		d, err := ParseClaudeUsage("Current week (all models): 1% used · resets "+tc.reset+" (Australia/Sydney)", now)
		if err != nil || str(d.WeeklyReset) != tc.want {
			t.Fatal(tc.reset, str(d.WeeklyReset), err)
		}
	}
}

func TestParseClaudeUsageRejects(t *testing.T) {
	for _, in := range []string{"", "private junk", "Current week (Fable): 2% used", "Current session: 2% used", "Current week (all models): 101% used", "Current week (all models): private% used"} {
		if _, err := ParseClaudeUsage(in, claudeNow); !errors.Is(err, errClaudeUsage) {
			t.Fatal("accepted", in, err)
		}
	}
}

func claudeReply(result string) []byte {
	b, _ := json.Marshal(map[string]any{"is_error": false, "num_turns": 0, "total_cost_usd": 0, "result": result})
	return b
}

func claudeFixture(t *testing.T, runner Runner) Claude {
	t.Helper()
	home := t.TempDir()
	for _, p := range []string{"work", "personal"} {
		if err := os.MkdirAll(filepath.Join(home, ".local", "share", "claude-usage", p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return Claude{Registry: provider.NewRegistry(nil), Runner: runner, Home: home, SnapshotDir: filepath.Join(home, "state", "snapshots"), CacheDir: filepath.Join(home, "state"), CacheTTL: 3 * time.Minute}
}

func TestClaudeLiveCache(t *testing.T) {
	calls := 0
	s := claudeFixture(t, nil)
	s.Env = []string{"KEEP=yes", "CLAUDE_CONFIG_DIR=/other", "CLAUDE_CODE_OAUTH_TOKEN=fixture", "ANTHROPIC_API_KEY=fixture", "CLAUDE_OAUTH_TOKEN_2=fixture"}
	s.Runner = readFunc(func(_ context.Context, op Operation, env []string) ([]byte, error) {
		calls++
		want := []string{"CLAUDE_CONFIG_DIR=" + filepath.Join(s.Home, ".local", "share", "claude-usage", "work"), "KEEP=yes", "SB_ACTIVE_ACCOUNT=claude/work"}
		if op != ClaudeUsage || !reflect.DeepEqual(env, want) {
			t.Fatal("operation/env", op)
		}
		return claudeReply(ultraUsage + "private advisory"), nil
	})
	read := func() Data {
		t.Helper()
		d, err := s.Read(context.Background(), "claude", "work")
		if err != nil || d.Weekly == nil || *d.Weekly != 57 || d.Notice != "" {
			t.Fatalf("read: %+v %v", d, err)
		}
		return d
	}
	path := filepath.Join(s.CacheDir, "claude-usage-cache-work.json")

	s.ReadOnly = true
	read()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("dry run wrote cache")
	}
	s.ReadOnly = false
	fresh := read()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("cache permissions", err)
	}
	raw, _ := os.ReadFile(path)
	for _, forbidden := range []string{"private", "subscription", "contributing"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatal("raw text cached")
		}
	}
	hit := read()
	if calls != 2 || fresh.Source != claudeUsageSource || fresh.Extra["cache_age_seconds"] != nil || hit.Source != claudeCachedSource || hit.Extra["cache_age_seconds"] == nil || hit.Extra["five_hour_window"] != "none" || hit.Extra["fable_weekly_used_pct"] != 0.0 || !hit.ObservedAt.Equal(fresh.ObservedAt) {
		t.Fatalf("cache hit: calls=%d %+v", calls, hit)
	}

	var q claudeQuota
	if json.Unmarshal(raw, &q) != nil {
		t.Fatal("cache decode")
	}
	q.ObservedAt = time.Now().Add(-4 * time.Minute)
	expired, _ := json.Marshal(q)
	if os.WriteFile(path, expired, 0o600) != nil {
		t.Fatal("write")
	}
	if read().Source != claudeUsageSource || calls != 3 {
		t.Fatal("expired cache not refetched")
	}
	if os.WriteFile(path, []byte(`{"prompt":"private"}`), 0o600) != nil {
		t.Fatal("write")
	}
	if read().Source != claudeUsageSource || calls != 4 {
		t.Fatal("invalid cache not refetched")
	}
}

func TestClaudeLiveFailureFallbacks(t *testing.T) {
	for name, tc := range map[string]struct {
		reply  string
		err    error
		notice string
	}{
		"command failed": {"", errors.New("private diagnostic"), string(errClaudeUsage)},
		"timeout":        {"", context.DeadlineExceeded, string(errClaudeTimeout)},
		"invalid json":   {"private diagnostic", nil, string(errClaudeUsage)},
		"is_error":       {`{"is_error":true,"result":"Current week (all models): 5% used"}`, nil, string(errClaudeUsage)},
		"model turn":     {`{"num_turns":1,"result":"Current week (all models): 5% used"}`, nil, string(errClaudeUsage)},
		"no weekly":      {`{"result":"private diagnostic"}`, nil, string(errClaudeUsage)},
	} {
		s := claudeFixture(t, nil)
		personal := "CLAUDE_CONFIG_DIR=" + filepath.Join(s.Home, ".local", "share", "claude-usage", "personal")
		s.Runner = readFunc(func(_ context.Context, op Operation, env []string) ([]byte, error) {
			if op == ClaudeLogin {
				return []byte(`{"loggedIn":true}`), nil
			}
			if contains(env, personal) {
				return claudeReply(ultraUsage), nil
			}
			return []byte(tc.reply), tc.err
		})
		report, code := Collect(context.Background(), Sources{"claude": s}, s.Registry, time.Second, time.Now())
		work, other := report.Accounts[0], report.Accounts[1]
		if code != 0 || work.Error == nil || *work.Error != tc.notice || work.WeeklyUsedPct != nil || !*work.LoginOK {
			t.Fatal(name, "login-only fallback", str(work.Error))
		}
		if other.Error != nil || *other.WeeklyUsedPct != 57 {
			t.Fatal(name, "other row affected")
		}
		if _, err := os.Stat(filepath.Join(s.CacheDir, "claude-usage-cache-work.json")); !os.IsNotExist(err) {
			t.Fatal(name, "failure cached")
		}
		raw, _ := json.Marshal(report)
		if strings.Contains(string(raw), "private") {
			t.Fatal(name, "raw output escaped")
		}

		snapshot := `{"observed_at":"2026-01-01T00:00:00Z","weekly_used_pct":12}`
		if os.MkdirAll(s.SnapshotDir, 0o700) != nil || os.WriteFile(filepath.Join(s.SnapshotDir, "claude-work.json"), []byte(snapshot), 0o600) != nil {
			t.Fatal("write snapshot")
		}
		d, err := s.Read(context.Background(), "claude", "work")
		if err != nil || d.Source != "claude statusline snapshot" || *d.Weekly != 12 || d.Notice != tc.notice+"; using statusline snapshot" {
			t.Fatalf("%s: snapshot fallback %+v %v", name, d, err)
		}
		// Live wins over any snapshot.
		d, err = s.Read(context.Background(), "claude", "personal")
		if err != nil || d.Source == "claude statusline snapshot" || *d.Weekly != 57 {
			t.Fatal(name, "live must win")
		}
	}
}

func TestClaudeLiveEligibility(t *testing.T) {
	ops := []Operation{}
	s := claudeFixture(t, readFunc(func(_ context.Context, op Operation, _ []string) ([]byte, error) {
		ops = append(ops, op)
		return []byte(`{"loggedIn":true}`), nil
	}))
	s.Registry = provider.NewRegistry([]provider.Spec{{Account: provider.Account{Tool: "claude", Profile: "token"}, TokenEnv: "FAKE_TOKEN"}})
	for _, profile := range []string{"token"} {
		if d, err := s.Read(context.Background(), "claude", profile); err != nil || d.Weekly != nil || d.Notice == "" {
			t.Fatal("login only", profile)
		}
	}
	if !reflect.DeepEqual(ops, []Operation{ClaudeLogin}) {
		t.Fatal("/usage without isolated config dir", ops)
	}
	if (Sources{"claude": s}).Timeout("claude") != 15*time.Second {
		t.Fatal("row timeout")
	}
}

// The fake child records its argv, proving the exact allowlisted command.
func TestClaudeUsageArgv(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$#\" \"$@\"\nprintf private >&2\n"
	if os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700) != nil {
		t.Fatal("write fake")
	}
	t.Setenv("PATH", dir)
	out, err := (Commands{}).Read(context.Background(), ClaudeUsage, []string{"PATH=" + dir})
	if err != nil || string(out) != "4\n-p\n/usage\n--output-format\njson\n" {
		t.Fatalf("argv %q %v", out, err)
	}
}
