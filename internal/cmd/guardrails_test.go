package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"switchboard/internal/usage"
)

// levels is a fake usage source giving each listed account a weekly reading;
// accounts not listed have unknown usage.
type levels map[string]float64

func (l levels) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	v, ok := l[tool+"/"+profile]
	if !ok {
		return (usage.Unsupported{}).Read(ctx, tool, profile)
	}
	return usage.Data{Source: "fake", ObservedAt: time.Now(), Weekly: &v}, nil
}

func TestStopAt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		usage  levels
		args   []string
		code   int
		stdout string
		says   string
	}{
		{"skips to next", levels{"codex/work": 90, "codex/personal": 10}, []string{"--stop-at", "80", "--dry-run", "codex"}, 0, "codex/personal", "sb: --stop-at 80%: skipping codex/work at 90%"},
		{"percent sign, at threshold", levels{"codex/work": 80, "codex/personal": 10}, []string{"--stop-at=80%", "--dry-run", "codex"}, 0, "codex/personal", "skipping codex/work"},
		{"none left", levels{"codex/work": 90, "codex/personal": 85}, []string{"--stop-at", "80", "--dry-run", "codex"}, 3, "", "(--stop-at 80%: codex/work at 90%, codex/personal at 85%)"},
		{"raises the default cap", levels{"codex/work": 96}, []string{"--stop-at", "97", "--dry-run", "codex"}, 0, "codex/work", ""},
		{"percent form raises the cap", levels{"codex/work": 96}, []string{"--stop-at", "97%", "--dry-run", "codex"}, 0, "codex/work", ""},
		{"default cap", levels{"codex/work": 96, "codex/personal": 96}, []string{"--dry-run", "codex"}, 3, "", "no eligible"},
		{"unknown skipped", levels{"codex/personal": 10}, []string{"--stop-at", "80", "--dry-run", "codex"}, 0, "codex/personal", "sb: --stop-at 80%: skipping codex/work: usage unknown"},
		{"all unknown", levels{}, []string{"--stop-at", "80", "--dry-run", "codex"}, 3, "", "(--stop-at 80%: codex/work: usage unknown, codex/personal: usage unknown)"},
		{"pinned over", levels{"codex/work": 90}, []string{"--stop-at", "80", "--dry-run", "codex", "work"}, 3, "", "pinned account codex/work is at 90%"},
		{"pinned under", levels{"codex/work": 50}, []string{"--stop-at", "80", "--dry-run", "codex", "work"}, 0, "codex/work", ""},
		{"pinned unknown", levels{"codex/personal": 10}, []string{"--stop-at", "80", "--account", "codex/work", "--dry-run", "codex"}, 3, "", "pinned account codex/work: usage unknown"},
		{"routed task", levels{"codex/work": 90, "codex/personal": 90, "claude/work": 5}, []string{"--stop-at", "80", "--dry-run", "fix bug"}, 0, "claude/work", ""},
		{"routed pin", levels{"codex/work": 90}, []string{"--account", "codex/work", "--stop-at", "80", "--dry-run", "fix bug"}, 3, "", "is at 90%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLimitRig(t, hopOn, "CLAUDE_OAUTH_TOKEN_2=fixture")
			r.app.UsageSource = tc.usage
			if code := r.run(tc.args...); code != tc.code {
				t.Fatalf("exit %d: %s", code, r.diag.String())
			}
			if tc.stdout != "" && !strings.HasPrefix(r.out.String(), tc.stdout) {
				t.Fatal(r.out.String())
			}
			if !strings.Contains(r.diag.String(), tc.says) {
				t.Fatal(r.diag.String())
			}
		})
	}
}

// A failover target must be under the threshold too.
func TestStopAtAppliesToFailover(t *testing.T) {
	r := newLimitRig(t, hopOn, "FAKE_EXIT=1", "FAKE_STDERR=ERROR: Your workspace is out of credits. Add credits to continue.")
	r.app.UsageSource = levels{"codex/work": 10, "codex/personal": 90}
	if r.run("--stop-at", "80", "codex", "--", "exec", "p") != 1 || !strings.Contains(r.diag.String(), "no eligible codex account to fail over to") {
		t.Fatal(r.diag.String())
	}
}

// The retry after a limit uses the same cap as the first pick, so --stop-at
// can both exclude a sibling and admit one above usage_exhausted_pct.
func TestStopAtRetryUsesCap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sibling float64
		flags   []string
		code    int
		runs    string
	}{
		{"raised cap admits sibling", 96, []string{"--stop-at", "97"}, 0, "codex/work codex/personal"},
		{"default cap skips sibling", 96, nil, 1, "codex/work"},
		{"lower cap skips sibling", 90, []string{"--stop-at", "80"}, 1, "codex/work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoffRig(t, hopOn, "codex/work")
			r.app.UsageSource = levels{"codex/work": 10, "codex/personal": tc.sibling}
			r.exec(tc.code, tc.runs, append(tc.flags, "codex", "--", "exec", "p")...)
			if tc.code != 0 {
				r.says("no eligible codex account to fail over to")
			}
		})
	}
}

// soon gives work and personal resets near enough that ranking takes them
// first, in that order, ahead of accounts with more headroom.
type soon struct{ levels }

func (s soon) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	d, err := s.levels.Read(ctx, tool, profile)
	if in, ok := map[string]time.Duration{"codex/work": time.Hour, "codex/personal": 2 * time.Hour}[tool+"/"+profile]; ok {
		reset := time.Now().Add(in).Format(time.RFC3339)
		d.WeeklyReset = &reset
	}
	return d, err
}

func TestStopAtRetrySkipsToEligible(t *testing.T) {
	config := hopOn
	for _, profile := range []string{"work", "personal", "third"} {
		config += "[[tool_accounts]]\nid = 'codex/" + profile + "'\nlabel = '" + profile + "'\n"
	}
	for _, tc := range []struct {
		flags []string
		runs  string
	}{
		{nil, "codex/work codex/personal"},
		{[]string{"--stop-at", "80"}, "codex/work codex/third"},
	} {
		t.Run(tc.runs, func(t *testing.T) {
			r := newHandoffRig(t, config, "codex/work")
			// work is first; the retry takes personal unless --stop-at excludes it.
			r.app.UsageSource = soon{levels{"codex/work": 10, "codex/personal": 85, "codex/third": 50}}
			r.exec(0, tc.runs, append(tc.flags, "codex", "--", "exec", "p")...)
		})
	}
}

// A routed run also reports accounts skipped outside the chosen family.
func TestStopAtReportsOtherFamilies(t *testing.T) {
	r := newLimitRig(t, hopOn, "CLAUDE_OAUTH_TOKEN_2=fixture")
	r.app.UsageSource = levels{"codex/work": 90, "codex/personal": 85, "claude/work": 5}
	if r.run("--stop-at", "80", "--dry-run", "run", "fix bug") != 0 || !strings.HasPrefix(r.out.String(), "claude/work") {
		t.Fatal(r.out.String(), r.diag.String())
	}
	for _, want := range []string{"skipping codex/work at 90%", "skipping codex/personal at 85%"} {
		if !strings.Contains(r.diag.String(), want) {
			t.Error("missing", want, r.diag.String())
		}
	}
}

func TestLaunchFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"--stop-at", "0", "codex"},
		{"--stop-at", "101", "codex"},
		{"--stop-at", "lots", "codex"},
		{"--stop-at", "50", "status"},
		{"--tag", "x", "usage"},
		{"--tag", "bad tag", "codex"},
		{"usage", "--interval", "5s"},
		{"usage", "--count", "1"},
		{"usage", "--watch", "--interval", "10ms"},
		{"usage", "--watch", "--alert-at", "200"},
		{"usage", "--by-tag", "--watch"},
		{"models", "nosuch"},
		{"models", "codex", "nosuch"},
	} {
		r := newLimitRig(t, "")
		r.app.UsageSource = forbiddenUsage{t}
		if code := r.run(args...); code != 2 {
			t.Errorf("%v: exit %d %s", args, code, r.diag.String())
		}
	}
}

// steps returns a higher reading on each read of codex/work.
type steps struct{ n *int }

func (s steps) Read(context.Context, string, string) (usage.Data, error) {
	*s.n++
	v := float64(10 * *s.n)
	reset := time.Now().Add(24*time.Hour + time.Duration(*s.n)*time.Second).Format(time.RFC3339)
	return usage.Data{Source: "fake", ObservedAt: time.Now(), Weekly: &v, WeeklyReset: &reset}, nil
}

func TestTagRecordAndReport(t *testing.T) {
	r := newLimitRig(t, "")
	reads := 0
	r.app.UsageSource = steps{&reads}
	for _, args := range [][]string{
		{"--tag", "review-1", "codex", "work", "exec", "secret prompt"},
		{"--tag", "review-1", "codex", "work", "exec", "secret prompt"},
		{"--tag", "other", "--account", "codex/work", "exec", "secret prompt"},
		{"--tag", "skipped", "codex", "work", "--", "--version"},
		{"--tag", "skipped", "--dry-run", "codex", "work"},
	} {
		if r.run(args...) != 0 {
			t.Fatal(r.diag.String())
		}
	}
	path := filepath.Join(filepath.Dir(r.statePath()), tagFile)
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "secret prompt") || strings.Contains(string(raw), "skipped") {
		t.Fatal(err, string(raw))
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("tag log mode")
	}
	r.app.UsageSource = forbiddenUsage{t}
	if r.run("usage", "--by-tag", "--json") != 0 {
		t.Fatal(r.diag.String())
	}
	var doc struct {
		ByTag []tagSummary `json:"by_tag"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &doc); err != nil || len(doc.ByTag) != 2 {
		t.Fatal(err, r.out.String())
	}
	got := doc.ByTag[1]
	if got.Tag != "review-1" || got.Runs != 2 || got.Accounts[0].Account != "codex/work" || *got.Accounts[0].WeeklyDeltaPct != 20 || got.Accounts[0].WeeklyMeasured != 2 || got.Accounts[0].FiveHourDeltaPct != nil {
		t.Fatalf("%+v", got)
	}
	if r.run("usage", "--by-tag") != 0 || !strings.Contains(r.out.String(), "review-1") || !strings.Contains(r.out.String(), "+20% (2/2)") {
		t.Fatal(r.out.String())
	}
	if r.run("usage", "--by-tag", "--plain") != 0 || !strings.Contains(r.out.String(), "other\tcodex/work\truns=1") {
		t.Fatal(r.out.String())
	}
}

func TestWindowDelta(t *testing.T) {
	a, b := 10.0, 12.0
	x, jitter, next := "2026-12-20T10:00:00+11:00", "2026-12-20T09:59:59+11:00", "2026-12-27T10:00:00+11:00"
	if d, ok := windowDelta(&a, &b, &x, &jitter); !ok || d != 2 {
		t.Fatal("jitter")
	}
	for _, c := range []struct {
		before, after   *float64
		beforeR, afterR *string
	}{{&a, &b, &x, &next}, {&b, &a, &x, &x}, {nil, &b, &x, &x}, {&a, &b, &x, nil}} {
		if _, ok := windowDelta(c.before, c.after, c.beforeR, c.afterR); ok {
			t.Fatal("measured across windows")
		}
	}
}

// fakeModels answers model listing without any CLI.
type fakeModels struct {
	calls *int
	fail  bool
}

func (f fakeModels) Read(_ context.Context, op usage.Operation, _ []string) ([]byte, error) {
	if f.calls != nil {
		*f.calls++
	}
	if f.fail {
		return nil, context.DeadlineExceeded
	}
	switch op {
	case usage.CodexModels:
		return []byte(`{"data":[{"id":"gpt-a","model":"gpt-a","isDefault":true},{"model":"gpt-hidden","hidden":true}],"nextCursor":null}`), nil
	case usage.GrokModels:
		return []byte(`{"_meta":{"modelState":{"currentModelId":"grok-b","availableModels":[{"modelId":"grok-a"},{"modelId":"grok-b"}]}}}`), nil
	case usage.AgyModels:
		return []byte("Fetching available models...\ngem-high\tGem (High)\n"), nil
	}
	return nil, context.Canceled
}

func modelRig(t *testing.T, config string) *limitRig {
	r := newLimitRig(t, config)
	r.app.ModelRunner = fakeModels{}
	return r
}

func TestModelsCommand(t *testing.T) {
	r := modelRig(t, "")
	for tool, want := range map[string]struct {
		id, source string
		n          int
		auth       bool
	}{
		"codex":  {"gpt-a", "live", 2, true},
		"grok":   {"grok-a", "live", 2, true},
		"agy":    {"gem-high", "live", 1, true},
		"claude": {"fable", "static", len([]string{"fable", "opus", "sonnet", "haiku", "a", "b", "c", "d"}), false},
	} {
		if r.run("--json", "models", tool) != 0 {
			t.Fatal(tool, r.diag.String())
		}
		var got accountModels
		if err := json.Unmarshal(r.out.Bytes(), &got); err != nil || got.Source != want.source || got.Authoritative != want.auth || len(got.Models) != want.n || got.Models[0].ID != want.id {
			t.Fatalf("%s: %s", tool, r.out.String())
		}
	}
	if r.run("models", "codex", "personal") != 0 || !strings.HasPrefix(r.out.String(), "codex/personal models (live from the CLI)") {
		t.Fatal(r.out.String())
	}
	if r.run("--plain", "models", "codex") != 0 || !strings.Contains(r.out.String(), "codex/work\tgpt-hidden\tlive\thidden") {
		t.Fatal(r.out.String())
	}
	r.app.ModelRunner = fakeModels{fail: true}
	if r.run("--json", "models", "codex") != 1 || !strings.Contains(r.out.String(), `"error":"model list unavailable`) {
		t.Fatal(r.out.String())
	}
}

func TestModelCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code int
		says string
	}{
		{"unsupported", []string{"codex", "work", "exec", "-m", "gpt-nope", "p"}, 2, "sb: model gpt-nope is not supported by codex/work; supported: gpt-a (sb models codex work; --no-model-check skips this)"},
		{"unsupported config form", []string{"codex", "work", "-c", "model=\"gpt-nope\""}, 2, "not supported"},
		{"dry run", []string{"--dry-run", "codex", "work", "--model=gpt-nope"}, 2, "not supported"},
		{"supported", []string{"codex", "work", "--model", "gpt-a"}, 0, ""},
		{"hidden is supported", []string{"codex", "work", "-m", "gpt-hidden"}, 0, ""},
		{"skipped", []string{"--no-model-check", "codex", "work", "-m", "gpt-nope"}, 0, ""},
		{"other provider", []string{"codex", "work", "--oss", "-m", "llama"}, 0, ""},
		{"static list only warns", []string{"claude", "work", "--", "--model", "claude-old"}, 0, "model claude-old is not in the static list for claude/work; passing it through"},
		{"prompt after --", []string{"codex", "work", "exec", "--", "-m", "gpt-nope"}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := modelRig(t, "")
			if code := r.run(tc.args...); code != tc.code || !strings.Contains(r.diag.String(), tc.says) {
				t.Fatalf("exit %d: %s", code, r.diag.String())
			}
		})
	}
	t.Run("config list and default_args", func(t *testing.T) {
		r := modelRig(t, "[[tool_accounts]]\nid = 'codex/work'\nmodels = ['only-this']\ndefault_args = ['-m', 'gpt-a']")
		if r.run("codex", "work") != 2 {
			t.Fatal("default_args model not checked", r.diag.String())
		}
		if r.run("codex", "work", "-m", "only-this") != 0 {
			t.Fatal(r.diag.String())
		}
	})
	t.Run("unreadable list passes", func(t *testing.T) {
		r := modelRig(t, "")
		r.app.ModelRunner = fakeModels{fail: true}
		if r.run("codex", "work", "-m", "gpt-nope") != 0 || !strings.Contains(r.diag.String(), "cannot check --model") {
			t.Fatal(r.diag.String())
		}
	})
	t.Run("cache is rechecked before refusing", func(t *testing.T) {
		r := modelRig(t, "")
		calls := 0
		r.app.ModelRunner = fakeModels{calls: &calls}
		r.run("codex", "work", "-m", "gpt-a")
		r.run("codex", "work", "-m", "gpt-a")
		if calls != 1 {
			t.Fatal("not cached", calls)
		}
		r.run("codex", "work", "-m", "gpt-nope")
		if calls != 2 {
			t.Fatal("stale cache trusted", calls)
		}
	})
}

func TestUsageWatch(t *testing.T) {
	r := newLimitRig(t, "")
	r.app.UsageSource = levels{"codex/work": 91, "codex/personal": 10}
	start := time.Now()
	if r.run("usage", "--watch", "--interval", "1s", "--count", "2", "--alert-at", "90%", "--json") != 0 {
		t.Fatal(r.diag.String())
	}
	lines := strings.Split(strings.TrimSpace(r.out.String()), "\n")
	if len(lines) != 2 || time.Since(start) < time.Second {
		t.Fatal(len(lines))
	}
	for _, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Fatal("not one document per line")
		}
	}
	if n := strings.Count(r.diag.String(), "sb: alert: codex/work weekly 91% used (threshold 90%)"); n != 1 || strings.Contains(r.diag.String(), "codex/personal") {
		t.Fatal(r.diag.String())
	}
}

func TestUsageWatchStopsOnSIGINT(t *testing.T) {
	r := newLimitRig(t, "")
	r.app.UsageSource = levels{"codex/work": 1}
	done := make(chan int)
	go func() { done <- r.app.Run([]string{"usage", "--watch", "--interval", "1h"}) }()
	time.Sleep(300 * time.Millisecond)
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatal(code, r.diag.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop")
	}
}
