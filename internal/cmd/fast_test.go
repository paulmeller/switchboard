package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"switchboard/internal/state"
	"switchboard/internal/usage"
)

type countingSource struct {
	calls *int
	reset time.Time
}

func (s countingSource) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	if tool != "codex" || profile != "work" {
		return (usage.Unsupported{}).Read(ctx, tool, profile)
	}
	*s.calls++
	used := float64(10 * *s.calls)
	d := usage.Data{Source: "fake", ObservedAt: time.Now(), Weekly: &used}
	if !s.reset.IsZero() {
		at := s.reset.Format(time.RFC3339)
		d.WeeklyReset = &at
	}
	return d, nil
}

type cachedDoc struct {
	Cached   bool  `json:"cached"`
	Age      int64 `json:"cache_age_seconds"`
	TTL      int64 `json:"cache_ttl_seconds"`
	Accounts []struct {
		Tool      string   `json:"tool"`
		Profile   string   `json:"profile"`
		Health    string   `json:"health"`
		Weekly    *float64 `json:"weekly_used_pct"`
		Remaining *float64 `json:"remaining_pct"`
		QuotaAge  *int64   `json:"quota_age_seconds"`
	} `json:"accounts"`
}

func statusJSON(t *testing.T, r *limitRig, args ...string) cachedDoc {
	t.Helper()
	if r.run(append([]string{"--json", "status"}, args...)...) != 0 {
		t.Fatal(r.diag.String())
	}
	var doc cachedDoc
	if err := json.Unmarshal(r.out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestStatusCache(t *testing.T) {
	r := newLimitRig(t, "")
	calls := 0
	r.app.UsageSource = countingSource{calls: &calls}
	cache := filepath.Join(filepath.Dir(r.statePath()), statusCacheFile)

	if r.run("--dry-run", "status") != 0 {
		t.Fatal(r.diag.String())
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatal("dry run wrote the cache")
	}
	calls = 0
	first := statusJSON(t, r)
	if first.Cached || calls != 1 || first.TTL != 120 || *first.Accounts[2].Weekly != 10 || *first.Accounts[2].Remaining != 90 || first.Accounts[2].QuotaAge == nil || first.Accounts[0].Remaining != nil {
		t.Fatalf("%+v", first)
	}
	if info, err := os.Stat(cache); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("cache mode")
	}
	probes := r.app.Probe.(*fakeProbe).calls
	second := statusJSON(t, r)
	if !second.Cached || calls != 1 || r.app.Probe.(*fakeProbe).calls != probes || *second.Accounts[2].Weekly != 10 {
		t.Fatalf("not served from cache: %+v", second)
	}
	// Cooldowns are never cached.
	if err := state.Save(r.statePath(), state.State{"codex/work": time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := statusJSON(t, r); !got.Cached || got.Accounts[2].Health != "cooldown" {
		t.Fatalf("%+v", got.Accounts[2])
	}
	if r.run("status") != 0 || !strings.Contains(r.diag.String(), "sb status --refresh probes again") || !strings.Contains(r.out.String(), "90%") {
		t.Fatal(r.out.String(), r.diag.String())
	}
	if got := statusJSON(t, r, "--refresh"); got.Cached || calls != 2 || *got.Accounts[2].Weekly != 20 {
		t.Fatalf("refresh: %+v", got)
	}
	// A new account set makes the cache useless.
	if err := os.WriteFile(r.cfg, []byte("[[tool_accounts]]\nid='codex/third'\nlabel='Third'\n[classifier]\nprovider='off'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := statusJSON(t, r); got.Cached {
		t.Fatal("cache for other accounts served")
	}
}

func TestStatusCacheExpiry(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		reset  time.Duration
	}{
		"ttl zero":     {"status_cache_ttl = '0s'", time.Hour},
		"ttl passed":   {"status_cache_ttl = '1ns'", time.Hour},
		"window reset": {"", -time.Minute},
	} {
		r := newLimitRig(t, tc.config)
		calls := 0
		r.app.UsageSource = countingSource{calls: &calls, reset: time.Now().Add(tc.reset)}
		statusJSON(t, r)
		if got := statusJSON(t, r); got.Cached || calls != 2 {
			t.Errorf("%s: cached=%t calls=%d", name, got.Cached, calls)
		}
	}
}

// headlessRig runs fake tools that record their argv, stdin and directory.
func headlessRig(t *testing.T, config string, env ...string) (*limitRig, string, string) {
	t.Helper()
	record, work := t.TempDir(), t.TempDir()
	// codex without --yes only runs inside a git repository.
	if err := os.Mkdir(filepath.Join(work, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := newLimitRig(t, config, append([]string{"FAKE_RECORD=" + record, "CLAUDE_OAUTH_TOKEN_2=fixture"}, env...)...)
	script := `#!/bin/sh
set -- "$@"; n=0; while [ -e "$FAKE_RECORD/$n" ]; do n=$((n+1)); done
d="$FAKE_RECORD/$n"; /bin/mkdir "$d"
printf '%s\n' "$SB_ACTIVE_ACCOUNT" > "$d/account"
printf '%s\n' "$PWD" > "$d/cwd"
printf '%s\n' "$@" > "$d/argv"
/bin/cat > "$d/stdin"
if [ "$n" = 0 ] && [ -n "$FAKE_LIMIT" ]; then printf '%s\n' "$FAKE_LIMIT" >&2; exit 1; fi
echo done
`
	bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
	for _, tool := range []string{"claude", "codex", "agy", "grok"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(prompt, []byte("do the secret thing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return r, work, prompt
}

func recorded(t *testing.T, r *limitRig, run, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.app.value("FAKE_RECORD"), run, name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestHeadlessRuns(t *testing.T) {
	for _, tc := range []struct {
		family, profile, argv, stdin string
	}{
		{"claude", "work", "-p --dangerously-skip-permissions --model opus", "do the secret thing"},
		{"codex", "work", "exec --cd CWD --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check -m opus -", "do the secret thing"},
		{"agy", "personal", "--disable-slash-commands --dangerously-skip-permissions --model opus --print do the secret thing", ""},
		{"grok", "cli", "--cwd CWD --always-approve -m opus --prompt-file FILE", ""},
	} {
		t.Run(tc.family, func(t *testing.T) {
			r, work, prompt := headlessRig(t, "")
			if r.run("--no-model-check", "headless", tc.family, tc.profile, "--cwd", work, "--prompt-file", prompt, "--yes", "--model", "opus") != 0 {
				t.Fatal(r.diag.String())
			}
			want := strings.NewReplacer("CWD", work, "FILE", prompt).Replace(tc.argv)
			if got := strings.Join(strings.Fields(recorded(t, r, "0", "argv")), " "); got != want {
				t.Fatalf("argv %q want %q", got, want)
			}
			if got := recorded(t, r, "0", "stdin"); got != tc.stdin {
				t.Fatalf("stdin %q", got)
			}
			if got := recorded(t, r, "0", "cwd"); got != work {
				t.Fatalf("cwd %q want %q", got, work)
			}
			log, err := os.ReadFile(filepath.Join(r.home, ".local", "share", "switchboard", "decisions.jsonl"))
			if err != nil || strings.Contains(string(log), "secret thing") {
				t.Fatal("prompt logged", err)
			}
		})
	}
}

func TestHeadlessWithoutYesPassesNoBypass(t *testing.T) {
	r, work, prompt := headlessRig(t, "")
	for _, family := range []string{"claude", "codex", "agy", "grok"} {
		if r.run("--dry-run", "headless", family, "--cwd", work, "--prompt-file", prompt) != 0 {
			t.Fatal(family, r.diag.String())
		}
		for _, flag := range []string{"dangerously", "always-approve", "skip-git-repo-check"} {
			if strings.Contains(r.out.String(), flag) {
				t.Fatal(family, r.out.String())
			}
		}
		if strings.Contains(r.out.String(), "secret thing") {
			t.Fatal("dry run printed the prompt")
		}
	}
	if entries, err := os.ReadDir(r.app.value("FAKE_RECORD")); err != nil || len(entries) != 0 {
		t.Fatal("dry run launched")
	}
}

func TestHeadlessDryRunJSON(t *testing.T) {
	r, work, _ := headlessRig(t, "[[tool_accounts]]\nid='codex/work'\ndefault_args=['-c','model_reasoning_effort=high']")
	r.app.In = strings.NewReader("from stdin")
	if r.run("--json", "--dry-run", "headless", "codex", "work", "--cwd", work, "--prompt-file", "-", "--yes") != 0 {
		t.Fatal(r.diag.String())
	}
	var got struct {
		Command  []string `json:"command"`
		Via      string   `json:"prompt_via"`
		File     *string  `json:"prompt_file"`
		Bypassed bool     `json:"approvals_bypassed"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := "codex -c model_reasoning_effort=high exec --cd " + work + " --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check -"
	if strings.Join(got.Command, " ") != want || got.Via != "stdin" || got.File != nil || !got.Bypassed {
		t.Fatalf("%+v", got)
	}
}

func TestHeadlessFailover(t *testing.T) {
	limit := "FAKE_LIMIT=ERROR: Your workspace is out of credits. Add credits to continue."
	r, work, prompt := headlessRig(t, hopOn, limit)
	if r.run("headless", "codex", "--cwd", work, "--prompt-file", prompt) != 0 {
		t.Fatal(r.diag.String())
	}
	first, second := recorded(t, r, "0", "account"), recorded(t, r, "1", "account")
	if first != "codex/work" || second != "codex/personal" || recorded(t, r, "1", "stdin") != "do the secret thing" || recorded(t, r, "1", "cwd") != work {
		t.Fatal(first, second, r.diag.String())
	}
	for name, tc := range map[string]struct {
		config string
		args   []string
		says   string
	}{
		"profile pin": {hopOn, []string{"headless", "codex", "work"}, "pinned runs"},
		"account pin": {hopOn, []string{"--account", "codex/work", "headless", "codex"}, "pinned runs"},
		"hop default": {"", []string{"headless", "codex"}, "codex_account_hop is off"},
	} {
		r, work, prompt := headlessRig(t, tc.config, limit)
		if r.run(append(tc.args, "--cwd", work, "--prompt-file", prompt)...) != 1 || !strings.Contains(r.diag.String(), tc.says) {
			t.Fatal(name, r.diag.String())
		}
	}
	// A family run never crosses to another family.
	r, work, prompt = headlessRig(t, "", "FAKE_LIMIT=You've hit your limit · resets 3pm")
	r.app.Probe = profileProbe{map[string]bool{"claude/work": true, "codex/work": true}}
	if r.run("headless", "claude", "--cwd", work, "--prompt-file", prompt) != 1 || !strings.Contains(r.diag.String(), "no eligible account") {
		t.Fatal(r.diag.String())
	}
}

func TestHeadlessValidation(t *testing.T) {
	r, work, prompt := headlessRig(t, "")
	empty := filepath.Join(t.TempDir(), "empty")
	big := filepath.Join(t.TempDir(), "big")
	if os.WriteFile(empty, []byte(" \n"), 0o600) != nil || os.WriteFile(big, []byte(strings.Repeat("a", 200<<10)), 0o600) != nil {
		t.Fatal("setup")
	}
	for name, args := range map[string][]string{
		"no prompt":       {"headless", "claude"},
		"family":          {"headless", "nosuch", "--prompt-file", prompt},
		"profile":         {"headless", "claude", "nosuch", "--prompt-file", prompt},
		"cwd":             {"headless", "claude", "--cwd", filepath.Join(work, "no"), "--prompt-file", prompt},
		"missing file":    {"headless", "claude", "--prompt-file", prompt + ".no"},
		"directory":       {"headless", "claude", "--prompt-file", work},
		"empty":           {"headless", "claude", "--prompt-file", empty},
		"too big for agy": {"headless", "agy", "--prompt-file", big},
		"model flag":      {"headless", "claude", "--prompt-file", prompt, "--model=--evil"},
		"wrong account":   {"--account", "codex/work", "headless", "claude", "--prompt-file", prompt},
	} {
		if code := r.run(args...); code != 2 {
			t.Errorf("%s: exit %d %s", name, code, r.diag.String())
		}
	}
}

func TestHeadlessUnsupportedModel(t *testing.T) {
	r, work, prompt := headlessRig(t, "")
	r.app.ModelRunner = fakeModels{}
	for _, args := range [][]string{{}, {"--dry-run"}} {
		if code := r.run(append(args, "headless", "codex", "work", "--cwd", work, "--prompt-file", prompt, "--model", "gpt-nope")...); code != 2 || !strings.Contains(r.diag.String(), "not supported") {
			t.Fatal(code, r.diag.String())
		}
	}
}
