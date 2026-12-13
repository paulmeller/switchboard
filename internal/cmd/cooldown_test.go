package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"switchboard/internal/state"
	"switchboard/internal/usage"
)

const claudeLimit = "You've hit your limit · resets 3pm (Australia/Sydney)"

// windowSource is a fake read-only usage source with one weekly window.
type windowSource struct {
	used  float64
	reset time.Time // zero: unknown
	calls *int
}

func (w windowSource) Read(context.Context, string, string) (usage.Data, error) {
	if w.calls != nil {
		*w.calls++
	}
	d := usage.Data{Source: "fake", ObservedAt: time.Now(), Weekly: &w.used}
	if !w.reset.IsZero() {
		at := w.reset.Format(time.RFC3339)
		d.WeeklyReset = &at
	}
	return d, nil
}

type limitRig struct {
	t         *testing.T
	home      string
	cfg       string
	out, diag bytes.Buffer
	app       App
}

// newLimitRig puts the fake CLI on PATH as all four tools.
func newLimitRig(t *testing.T, config string, env ...string) *limitRig {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("testdata", "fake-limit-cli.sh"))
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, tool := range []string{"claude", "codex", "agy", "grok"} {
		if err := os.WriteFile(filepath.Join(bin, tool), script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	r := &limitRig{t: t, home: t.TempDir(), cfg: filepath.Join(t.TempDir(), "config.toml")}
	if err := os.WriteFile(r.cfg, []byte(config+"\n[classifier]\nprovider = 'off'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.app = App{
		Out: &r.out, Err: &r.diag, Home: r.home,
		Env:         append([]string{"PATH=" + bin, "SB_CONFIG=" + r.cfg, "CLAUDE_OAUTH_TOKEN_1=fixture"}, env...),
		Probe:       &fakeProbe{signed: true},
		UsageSource: usage.Unsupported{},
		Classifier:  forbiddenClassifier{t},
	}
	return r
}

func (r *limitRig) run(args ...string) int {
	r.out.Reset()
	r.diag.Reset()
	return r.app.Run(args)
}

func (r *limitRig) statePath() string { return state.Path(r.home, "") }

func (r *limitRig) cooldown(id string) (time.Time, state.Reason) {
	r.t.Helper()
	s, err := state.Load(r.statePath())
	if err != nil {
		r.t.Fatal(err)
	}
	why, _ := state.LoadReasons(r.statePath()).For(id, s[id])
	return s[id], why
}

func (r *limitRig) noCooldownFiles() {
	r.t.Helper()
	for _, path := range []string{r.statePath(), state.MetaPath(r.statePath())} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			r.t.Fatalf("unexpected cooldown state %s", filepath.Base(path))
		}
	}
}

// assertNotPersisted fails if any file sb wrote contains output text.
func (r *limitRig) assertNotPersisted(fragments ...string) {
	r.t.Helper()
	files := 0
	err := filepath.WalkDir(r.home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		b, err := os.ReadFile(path)
		for _, f := range fragments {
			if bytes.Contains(b, []byte(f)) {
				r.t.Errorf("output text persisted in %s", filepath.Base(path))
			}
		}
		return err
	})
	if err != nil || files == 0 {
		r.t.Fatal("nothing to scan", err)
	}
}

func sydney(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Australia/Sydney")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func about(got time.Time, want time.Duration) bool {
	d := time.Until(got) - want
	return d > -time.Minute && d <= time.Minute
}

type statusDoc struct {
	Accounts []map[string]any `json:"accounts"`
}

func (r *limitRig) statusRow(id string) map[string]any {
	r.t.Helper()
	if r.run("--json", "status") != 0 {
		r.t.Fatal(r.diag.String())
	}
	var doc statusDoc
	if json.Unmarshal(r.out.Bytes(), &doc) != nil {
		r.t.Fatal("invalid status JSON")
	}
	for _, row := range doc.Accounts {
		if row["tool"].(string)+"/"+row["profile"].(string) == id {
			return row
		}
	}
	r.t.Fatal("missing status row " + id)
	return nil
}

func TestAutoCooldownFromExecOutput(t *testing.T) {
	r := newLimitRig(t, "", "FAKE_STDOUT=SECRET-TASK-OUTPUT\n"+claudeLimit, "FAKE_STDERR=SECRET-DIAGNOSTIC", "FAKE_EXIT=1")
	if code := r.run("--account", "claude/work", "exec", "design api"); code != 1 {
		t.Fatalf("exit %d, want the child's 1: %s", code, r.diag.String())
	}
	// Child streams pass through unchanged.
	if r.out.String() != "SECRET-TASK-OUTPUT\n"+claudeLimit+"\n" || !strings.Contains(r.diag.String(), "SECRET-DIAGNOSTIC\n") {
		t.Fatalf("streams changed: %q %q", r.out.String(), r.diag.String())
	}
	until, why := r.cooldown("claude/work")
	local := until.In(sydney(t))
	if local.Hour() != 15 || local.Minute() != 0 || !until.After(time.Now()) || time.Until(until) > 25*time.Hour {
		t.Fatal("reset not parsed from output", until)
	}
	if why.Kind != "usage_limit" || why.Source != "claude output" || why.SetBy != "auto" {
		t.Fatalf("reason %+v", why)
	}
	if !strings.Contains(r.diag.String(), "sb: claude/work hit its usage limit; cooldown until ") || !strings.Contains(r.diag.String(), "(from claude output)") {
		t.Fatal("missing notice: " + r.diag.String())
	}
	row := r.statusRow("claude/work")
	if row["cooldown_until"] != local.Format(time.RFC3339) || row["cooldown_kind"] != "usage_limit" || row["cooldown_source"] != "claude output" || row["cooldown_set_by"] != "auto" || row["login_ok"] != true {
		t.Fatalf("status row %v", row)
	}
	if other := r.statusRow("claude/personal"); other["cooldown_until"] != nil {
		t.Fatal("only the account that hit the limit cools down")
	}
	for _, path := range []string{r.statePath(), state.MetaPath(r.statePath())} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatal("state not 0600", err)
		}
	}
	r.assertNotPersisted("SECRET", "hit your limit", "resets 3pm")
	// Routing now skips the cooled account.
	if r.run("--account", "claude/work", "exec", "design api") != 3 {
		t.Fatal("cooled account still routed")
	}
}

func TestAutoCooldownFallbacks(t *testing.T) {
	const noReset = "ERROR: You’ve hit your usage limit. Try again later."
	exec := []string{"--account", "codex/work", "exec", "x"}

	t.Run("configured default", func(t *testing.T) {
		r := newLimitRig(t, "[cooldown]\ndefault = '2h'", "FAKE_STDERR="+noReset, "FAKE_EXIT=1")
		if r.run(exec...) != 1 {
			t.Fatal(r.diag.String())
		}
		until, why := r.cooldown("codex/work")
		if !about(until, 2*time.Hour) || why.Source != "default" || why.Kind != "usage_limit" {
			t.Fatal(until, why)
		}
		r.assertNotPersisted("usage limit.", "Try again")
	})
	t.Run("usage reset", func(t *testing.T) {
		r := newLimitRig(t, "", "FAKE_STDERR="+noReset, "FAKE_EXIT=1")
		r.app.UsageSource = windowSource{used: 100, reset: time.Now().Add(5 * time.Hour)}
		r.run(exec...)
		until, why := r.cooldown("codex/work")
		if !about(until, 5*time.Hour) || why.Source != "live usage" {
			t.Fatal(until, why)
		}
	})
	t.Run("rate limit ignores partly used window", func(t *testing.T) {
		r := newLimitRig(t, "", "FAKE_STDERR=ERROR: exceeded retry limit, last status: 429 Too Many Requests", "FAKE_EXIT=1")
		r.app.UsageSource = windowSource{used: 97, reset: time.Now().Add(100 * time.Hour)}
		r.run(exec...)
		until, why := r.cooldown("codex/work")
		if !about(until, time.Hour) || why.Source != "default" || why.Kind != "rate_limit" {
			t.Fatal(until, why)
		}
	})
	t.Run("capped at 720h", func(t *testing.T) {
		r := newLimitRig(t, "", "FAKE_STDERR=ERROR: You've hit your usage limit. Try again in 90 days.", "FAKE_EXIT=1")
		r.run(exec...)
		if until, _ := r.cooldown("codex/work"); !about(until, 720*time.Hour) {
			t.Fatal(until)
		}
	})
	t.Run("silent failure with full usage", func(t *testing.T) {
		r := newLimitRig(t, "", "FAKE_EXIT=1")
		r.app.UsageSource = windowSource{used: 100, reset: time.Now().Add(3 * time.Hour)}
		r.run(exec...)
		until, why := r.cooldown("codex/work")
		if !about(until, 3*time.Hour) || why.Source != "live usage" || why.Kind != "usage_limit" {
			t.Fatal(until, why)
		}
	})
	t.Run("ordinary failure", func(t *testing.T) {
		r := newLimitRig(t, "", "FAKE_STDERR=--- FAIL: TestRateLimit (429 rate limit)", "FAKE_EXIT=2")
		r.app.UsageSource = windowSource{used: 99, reset: time.Now().Add(3 * time.Hour)}
		if r.run(exec...) != 2 {
			t.Fatal("exit status changed")
		}
		r.noCooldownFiles()
	})
	t.Run("success mentioning rate limit", func(t *testing.T) {
		r := newLimitRig(t, "", "FAKE_STDOUT=added rate limit handling\n"+noReset)
		r.app.UsageSource = forbiddenUsage{t}
		if r.run(exec...) != 0 {
			t.Fatal(r.diag.String())
		}
		r.noCooldownFiles()
	})
}

func TestAutoCooldownNeverShortens(t *testing.T) {
	r := newLimitRig(t, "", "FAKE_STDERR=ERROR: You've hit your usage limit. Try again in 2h.", "FAKE_EXIT=1")
	if r.run("cooldown", "codex/work", "--duration=48h") != 0 {
		t.Fatal(r.diag.String())
	}
	before, why := r.cooldown("codex/work")
	if why.SetBy != "manual" || why.Kind != "manual" {
		t.Fatal(why)
	}
	// A pinned family launch ignores cooldowns, so it can hit the limit again.
	if r.run("codex", "work") != 1 {
		t.Fatal(r.diag.String())
	}
	after, why := r.cooldown("codex/work")
	if !after.Equal(before) || why.SetBy != "manual" || strings.Contains(r.diag.String(), "cooldown until") {
		t.Fatal("longer cooldown shortened", before, after, why)
	}
}

func TestAutoCooldownDisabledAndDryRun(t *testing.T) {
	env := []string{"FAKE_STDERR=ERROR: You've hit your usage limit. Try again in 2h.", "FAKE_EXIT=1"}
	r := newLimitRig(t, "[cooldown]\nauto = false", env...)
	r.app.UsageSource = forbiddenUsage{t}
	if r.run("--account", "codex/work", "exec", "x") != 1 || !strings.Contains(r.diag.String(), "usage limit") {
		t.Fatal("child output or status lost: " + r.diag.String())
	}
	r.noCooldownFiles()

	r = newLimitRig(t, "", env...)
	r.app.UsageSource = forbiddenUsage{t}
	for _, args := range [][]string{
		{"--dry-run", "--account", "codex/work", "exec", "x"},
		{"--dry-run", "codex", "work"},
		{"--dry-run", "cooldown", "codex/work"},
		{"--dry-run", "cooldown", "codex/work", "--clear"},
	} {
		if r.run(args...) != 0 {
			t.Fatal(r.diag.String())
		}
		r.noCooldownFiles()
	}
}

func TestInteractivePostRunCheck(t *testing.T) {
	// A terminal launch keeps the real descriptors, so the fake prints nothing.
	tty := true
	for _, tc := range []struct {
		name string
		used float64
		args []string
		want bool
	}{
		{"fully used", 100, []string{"claude", "work"}, true},
		{"exhausted is not fully used", 99, []string{"claude", "work"}, false},
		{"routed task", 100, []string{"--account", "claude/work", "design it"}, true},
		{"version only", 100, []string{"claude", "work", "--", "--version"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLimitRig(t, "")
			r.app.Terminal = &tty
			calls := 0
			r.app.UsageSource = windowSource{used: tc.used, reset: time.Now().Add(4 * time.Hour), calls: &calls}
			if r.run(tc.args...) != 0 {
				t.Fatal(r.diag.String())
			}
			if !tc.want {
				r.noCooldownFiles()
				return
			}
			until, why := r.cooldown("claude/work")
			if calls != 1 || !about(until, 4*time.Hour) || why.Source != "live usage" || why.Kind != "usage_limit" || why.SetBy != "auto" {
				t.Fatal(calls, until, why)
			}
		})
	}
	t.Run("unknown reset uses default", func(t *testing.T) {
		r := newLimitRig(t, "")
		r.app.Terminal = &tty
		r.app.UsageSource = windowSource{used: 100}
		r.run("claude", "work")
		if until, why := r.cooldown("claude/work"); !about(until, time.Hour) || why.Source != "default" {
			t.Fatal(until, why)
		}
	})
	t.Run("grok without a quota reading", func(t *testing.T) {
		r := newLimitRig(t, "")
		r.app.Terminal = &tty
		r.app.UsageSource = usage.Unsupported{}
		if r.run("grok", "cli") != 0 {
			t.Fatal(r.diag.String())
		}
		r.noCooldownFiles()
	})
	t.Run("fresh cached full row", func(t *testing.T) {
		r := newLimitRig(t, "")
		r.app.Terminal = &tty
		r.app.UsageSource = forbiddenUsage{t}
		reset := time.Now().Add(6 * time.Hour).Format(time.RFC3339)
		cache := []map[string]any{{"tool": "codex", "profile": "work", "at": time.Now(), "weekly_used_pct": 100, "weekly_resets_at": reset}}
		if state.SaveJSON(filepath.Join(filepath.Dir(r.statePath()), "usage-cache.json"), cache) != nil {
			t.Fatal("cache")
		}
		r.run("codex", "work")
		if until, why := r.cooldown("codex/work"); !about(until, 6*time.Hour) || why.Source != "live usage" {
			t.Fatal(until, why)
		}
	})
}

func TestAutoCooldownThroughMCP(t *testing.T) {
	r := newLimitRig(t, "", "FAKE_STDERR=ERROR: You've hit your usage limit. Try again in 2h.", "FAKE_EXIT=1")
	r.app.In = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sb_exec","arguments":{"task":"x","account":"codex/work"}}}` + "\n")
	if r.run("mcp") != 0 {
		t.Fatal(r.diag.String())
	}
	var resp map[string]any
	if json.Unmarshal(r.out.Bytes(), &resp) != nil || !strings.Contains(r.out.String(), "cooldown until") {
		t.Fatal("JSON-RPC stream not isolated or notice lost: " + r.out.String())
	}
	if until, why := r.cooldown("codex/work"); !about(until, 2*time.Hour) || why.Source != "codex output" {
		t.Fatal(until, why)
	}
}

func TestCooldownClear(t *testing.T) {
	r := newLimitRig(t, "")
	if r.run("cooldown", "codex/work") != 0 || r.run("cooldown", "claude/work") != 0 {
		t.Fatal(r.diag.String())
	}
	if r.run("cooldown", "codex/work", "--clear", "--duration=1h") != 2 {
		t.Fatal("conflicting flags accepted")
	}
	if r.run("--dry-run", "--json", "cooldown", "codex/work", "--clear") != 0 || !strings.Contains(r.out.String(), `"cleared":false`) {
		t.Fatal(r.out.String())
	}
	if until, _ := r.cooldown("codex/work"); until.IsZero() {
		t.Fatal("dry-run cleared")
	}
	if r.run("--json", "cooldown", "codex/work", "--clear") != 0 || !strings.Contains(r.out.String(), `"cleared":true`) {
		t.Fatal(r.out.String())
	}
	if until, _ := r.cooldown("codex/work"); !until.IsZero() {
		t.Fatal("not cleared")
	}
	if until, why := r.cooldown("claude/work"); until.IsZero() || why.SetBy != "manual" {
		t.Fatal("other cooldown lost")
	}
	if r.run("cooldown", "codex/work", "--clear") != 0 || !strings.Contains(r.out.String(), "no cooldown to clear") {
		t.Fatal(r.out.String())
	}
	if r.run("--plain", "status") != 0 || !strings.Contains(r.out.String(), "claude\twork\tsigned-in\t-\tcooldown until ") || !strings.Contains(r.out.String(), "(manual)") || !strings.Contains(r.out.String(), "codex\twork\tsigned-in\t-\t-\tdomain=null\thealth=unknown\tleft=null\tcache_age=0s\n") {
		t.Fatal(r.out.String())
	}
}

// Run with: go test -v -run TestDemoAutoCooldown ./internal/cmd/
func TestDemoAutoCooldown(t *testing.T) {
	r := newLimitRig(t, "", "FAKE_STDOUT="+claudeLimit, "FAKE_EXIT=1")
	r.app.Probe = profileProbe{map[string]bool{"claude/work": true, "claude/personal": true}}
	show := func(command string, code int) {
		t.Logf("$ %s", command)
		for _, line := range strings.Split(strings.TrimSpace(r.out.String()+r.diag.String()), "\n") {
			t.Logf("  %s", line)
		}
		t.Logf("  (exit %d)", code)
	}

	code := r.run("--account", "claude/work", "exec", "design the API")
	show("sb --account claude/work exec 'design the API'   # fake claude hits its limit", code)
	// The date is included once 3pm has passed today.
	if code != 1 || !strings.Contains(r.diag.String(), "claude/work hit its usage limit; cooldown until ") || !strings.Contains(r.diag.String(), "15:00 AE") {
		t.Fatal("no automatic cooldown")
	}

	code = r.run("status")
	show("sb status", code)
	if code != 0 || !strings.Contains(r.out.String(), "(auto: usage_limit, from claude output)") {
		t.Fatal("status does not show the cooldown")
	}

	code = r.run("--dry-run", "claude")
	show("sb --dry-run claude   # routes around the cooled account", code)
	if code != 0 || !strings.HasPrefix(r.out.String(), "claude/personal\t") {
		t.Fatal("cooled account not skipped")
	}

	code = r.run("cooldown", "claude/work", "--clear")
	show("sb cooldown claude/work --clear", code)
	if code != 0 {
		t.Fatal("clear failed")
	}
}
