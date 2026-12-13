package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"switchboard/internal/decision"
	"switchboard/internal/usage"
)

type handoffRig struct {
	*limitRig
	record string // where the fake CLIs write what they received
}

// newHandoffRig puts the handoff fake on PATH as all four tools, with the real
// git beside it, and runs in an empty directory outside any repository.
func newHandoffRig(t *testing.T, config, limited string, env ...string) *handoffRig {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	script, err := os.ReadFile(filepath.Join("testdata", "fake-handoff-cli.sh"))
	if err != nil {
		t.Fatal(err)
	}
	record, work := t.TempDir(), t.TempDir()
	env = append([]string{
		"FAKE_RECORD=" + record, "FAKE_LIMITED=" + limited, "CLAUDE_OAUTH_TOKEN_2=fixture",
		"GIT_CEILING_DIRECTORIES=" + filepath.Dir(work), "GIT_CONFIG_NOSYSTEM=1",
	}, env...)
	r := &handoffRig{limitRig: newLimitRig(t, holdCodexPrimary(config), env...), record: record}
	bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
	for _, tool := range []string{"claude", "codex", "agy", "grok"} {
		if err := os.WriteFile(filepath.Join(bin, tool), script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	return r
}

// repo turns the working directory into a git repository with one modified and
// one untracked file.
func (r *handoffRig) repo() {
	r.t.Helper()
	git := func(args ...string) {
		c := exec.Command("git", args...)
		c.Env = []string{"HOME=" + r.record, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test"}
		if out, err := c.CombinedOutput(); err != nil {
			r.t.Fatal(string(out))
		}
	}
	write := func(name, text string) {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	git("init", "-q")
	write("api.go", "package api\n")
	git("add", "api.go")
	git("commit", "-qm", "start")
	write("api.go", "package api\n\n// half-finished handler\n")
	write("api_test.go", "package api\n")
}

func (r *handoffRig) runs() []string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.record, "runs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func (r *handoffRig) received(id, what string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.record, strings.Replace(id, "/", "-", 1)+"."+what))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// exec runs `sb exec task` and checks the exit status and the accounts launched.
func (r *handoffRig) exec(wantCode int, wantRuns string, args ...string) {
	r.t.Helper()
	if len(args) == 0 {
		args = []string{"exec", "build the thing"}
	}
	if code := r.run(args...); code != wantCode {
		r.t.Fatalf("exit %d, want %d: %s", code, wantCode, r.diag.String())
	}
	if got := strings.Join(r.runs(), " "); got != wantRuns {
		r.t.Fatalf("launched %q, want %q\n%s", got, wantRuns, r.diag.String())
	}
}

func (r *handoffRig) says(fragment string) {
	r.t.Helper()
	if !strings.Contains(r.diag.String(), fragment) {
		r.t.Fatalf("stderr missing %q:\n%s", fragment, r.diag.String())
	}
}

func (r *handoffRig) decisions() []decision.Decision {
	r.t.Helper()
	records, err := decision.Read(decision.Path(r.home, ""))
	if err != nil {
		r.t.Fatal(err)
	}
	return records
}

func TestHandoffSameFamilyThenCrossFamily(t *testing.T) {
	r := newHandoffRig(t, "default = 'claude'", "claude/work claude/personal")
	r.exec(0, "claude/work claude/personal codex/work")
	r.says("sb: handoff 1/2 claude/work -> claude/personal (usage_limit, resets ")
	r.says("sb: handoff 2/2 claude/personal -> codex/work (usage_limit, resets ")
	if !strings.HasSuffix(r.out.String(), "done by codex/work\n") {
		t.Fatal("final output: " + r.out.String())
	}
	// Each tool gets its own headless argv.
	if r.received("claude/personal", "flag") != "-p" || r.received("codex/work", "flag") != "exec" {
		t.Fatal("wrong headless argv")
	}
	for _, id := range []string{"claude/work", "claude/personal"} {
		if until, why := r.cooldown(id); !until.After(time.Now()) || why.SetBy != "auto" || why.Kind != "usage_limit" {
			t.Fatal("no auto cooldown for "+id, why)
		}
	}
	// The second briefing describes the latest stop and keeps one copy of the task.
	second := r.received("codex/work", "prompt")
	if !strings.Contains(second, "handoff 2 of at most 2") || !strings.Contains(second, "Previous account: claude/personal.") || strings.Count(second, "build the thing") != 1 {
		t.Fatal(second)
	}
	got := r.decisions()
	if len(got) != 3 {
		t.Fatal("want one record per attempt", len(got))
	}
	for i, want := range []struct {
		account, reason string
		code            int
	}{
		{"claude/work", "unknown usage", 1},
		{"claude/personal", "handoff from claude/work: usage_limit", 1},
		{"codex/work", "handoff from claude/personal: usage_limit", 0},
	} {
		d := got[i]
		if d.Account != want.account || !strings.Contains(d.Reason, want.reason) || d.ExitCode == nil || *d.ExitCode != want.code || d.Task == nil || *d.Task != "build the thing" || d.Label != nil {
			t.Fatalf("record %d: %+v", i, d)
		}
	}
}

func TestHandoffBriefing(t *testing.T) {
	task := "implement the parser\n\n  keep the indentation, \"quotes\" and $VARS"
	r := newHandoffRig(t, "default = 'claude'", "claude/work",
		"FAKE_WORK=\x1b[32mFIXTURE-OUTPUT wrote api.go\x1b[0m\nprogress 10%\rprogress 90%")
	r.repo()
	r.exec(0, "claude/work claude/personal", "exec", task)
	got := r.received("claude/personal", "prompt")
	for _, want := range []string{
		"This is a continuation",
		"Previous account: claude/work. It stopped on a usage limit (usage_limit, resets ",
		"15:00 AE",
		"== Original task ==\n" + task + "\n== End of original task ==\n",
		"Inspect `git status` and `git diff` before continuing, and do not redo finished work.",
		"git status --porcelain=v1:\n>  M api.go\n> ?? api_test.go\n",
		"git diff --stat:\n>  api.go | 2 ++\n>  1 file changed, 2 insertions(+)\n",
		"> FIXTURE-OUTPUT wrote api.go\n> progress 90%\n> You've hit your limit",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("briefing missing %q", want)
		}
	}
	if strings.ContainsAny(got, "\x1b\r") || strings.Contains(got, "progress 10%") || len(got) > 8192 {
		t.Error("briefing not cleaned or bounded")
	}
	if t.Failed() {
		t.Log(got)
	}
	r.assertNotPersisted("FIXTURE-OUTPUT", "hit your limit", "continuation of a job", "api_test.go")
}

func TestHandoffBriefingBounded(t *testing.T) {
	noise := strings.Repeat("FIXTURE-OUTPUT noisy line of output\n", 500) + "the last thing done"
	r := newHandoffRig(t, "default = 'claude'\n[handoff]\nbriefing_max_bytes = 1500\n[log]\nredact_task = true", "claude/work", "FAKE_WORK="+noise)
	r.repo()
	for i := range 100 {
		if err := os.WriteFile(strings.Repeat("x", 40)+string(rune('a'+i%26))+string(rune('a'+i/26)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.exec(0, "claude/work claude/personal")
	got := r.received("claude/personal", "prompt")
	if len(got) > 1500 || len(got) < 1000 || !strings.Contains(got, "build the thing") || !strings.Contains(got, "[truncated]") || !strings.Contains(got, "> the last thing done\n") || !strings.Contains(got, "1 file changed") {
		t.Fatal(len(got), got)
	}
	// redact_task applies to handoff records too.
	for _, d := range r.decisions() {
		if d.Task != nil {
			t.Fatal("task not redacted")
		}
	}
	r.assertNotPersisted("FIXTURE-OUTPUT", "the last thing done", "build the thing")
}

func TestHandoffOutsideGitAndStdin(t *testing.T) {
	r := newHandoffRig(t, "default = 'claude'", "claude/work")
	r.app.In = strings.NewReader("piped input")
	r.exec(0, "claude/work claude/personal")
	got := r.received("claude/personal", "prompt")
	if strings.Contains(got, "Working tree") || !strings.Contains(got, "Check what has already been done") {
		t.Fatal(got)
	}
	// Input already offered to the first run is not replayed in part.
	if r.received("claude/personal", "stdin") != "" {
		t.Fatal("stdin passed to the continuation")
	}
}

func TestHandoffCodexAccountHop(t *testing.T) {
	t.Run("blocked by default", func(t *testing.T) {
		r := newHandoffRig(t, "", "codex/work")
		r.exec(0, "codex/work claude/work")
		r.says("sb: handoff 1/2 codex/work -> claude/work (usage_limit")
		if until, why := r.cooldown("codex/work"); until.IsZero() || why.Source != "codex output" {
			t.Fatal("Codex cooldown detection must stay on", why)
		}
	})
	t.Run("allowed by config", func(t *testing.T) {
		r := newHandoffRig(t, "[handoff]\ncodex_account_hop = true", "codex/work")
		r.exec(0, "codex/work codex/personal")
	})
	t.Run("not through another family either", func(t *testing.T) {
		r := newHandoffRig(t, "[handoff]\nmax_handoffs = 9", "codex/work claude/work claude/personal")
		r.exec(1, "codex/work claude/work claude/personal")
		r.says("codex_account_hop is off")
	})
	t.Run("first Codex account later in the chain", func(t *testing.T) {
		r := newHandoffRig(t, "default = 'claude'\n[handoff]\nmax_handoffs = 9", "claude/work claude/personal codex/work")
		r.exec(1, "claude/work claude/personal codex/work")
	})
}

func TestHandoffNeverFallsBackToAgyOrGrok(t *testing.T) {
	const all = "claude/work claude/personal codex/work codex/personal"
	for def, runs := range map[string]string{
		"claude": "claude/work claude/personal codex/work codex/personal",
		"codex":  "codex/work codex/personal claude/work claude/personal",
	} {
		t.Run("from "+def, func(t *testing.T) {
			r := newHandoffRig(t, "default = '"+def+"'\n[handoff]\nmax_handoffs = 9\ncodex_account_hop = true", all)
			r.exec(1, runs)
			r.says("sb: handoff stopped: no eligible account")
			r.says("exit status 1")
			last := r.decisions()
			if d := last[len(last)-1]; d.Account != "" || d.Family != "" || !strings.HasSuffix(d.Reason, "usage_limit; no eligible account") {
				t.Fatalf("%+v", d)
			}
		})
	}
	t.Run("metered fallback allowed", func(t *testing.T) {
		r := newHandoffRig(t, "default = 'claude'\nallow_metered_fallback = true\n[handoff]\nmax_handoffs = 9\ncodex_account_hop = true", all)
		r.exec(0, "claude/work claude/personal codex/work codex/personal grok/cli")
	})
	t.Run("grok selected", func(t *testing.T) {
		cfg := "default = 'grok'\n[[tool_accounts]]\nid = 'grok/a'\nlabel = 'a'\n[[tool_accounts]]\nid = 'grok/b'\nlabel = 'b'"
		r := newHandoffRig(t, cfg, "grok/a")
		r.exec(0, "grok/a grok/b")
		r.says("(rate_limit)") // no reset is known, so none is claimed
	})
}

// fillsUp reports one account as fully used from its second reading on.
type fillsUp struct {
	id    string
	reads *int
}

func (f fillsUp) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	if tool+"/"+profile != f.id {
		return usage.Data{}, errors.New("unknown")
	}
	*f.reads++
	used := 10.0
	if *f.reads > 1 {
		used = 100
	}
	return profileUsage{f.id: used}.Read(ctx, tool, profile)
}

// profileUsage reports a fixed weekly percentage per account.
type profileUsage map[string]float64

func (p profileUsage) Read(_ context.Context, tool, profile string) (usage.Data, error) {
	v, ok := p[tool+"/"+profile]
	if !ok {
		return usage.Data{}, errors.New("unknown")
	}
	// Far enough away that "expiring soon" ranking does not apply.
	reset := time.Now().Add(100 * time.Hour).Format(time.RFC3339)
	return usage.Data{Source: "fake", ObservedAt: time.Now(), Weekly: &v, WeeklyReset: &reset}, nil
}

func TestHandoffAgyQuotaPool(t *testing.T) {
	accounts := func(ids ...string) string {
		out := "default = 'agy'"
		for _, id := range ids {
			out += "\n[[tool_accounts]]\nid = 'agy/" + id + "'\nlabel = '" + id + "'"
			if id != "solo" {
				out += "\nquota_pool = 'shared'"
			}
		}
		return out
	}
	t.Run("pool member never replaces the representative", func(t *testing.T) {
		r := newHandoffRig(t, accounts("work", "kelly"), "agy/work")
		r.exec(0, "agy/work claude/work")
		r.says("agy/work -> claude/work")
	})
	t.Run("exhausted representative is excluded, not replaced", func(t *testing.T) {
		r := newHandoffRig(t, accounts("solo", "work", "kelly"), "agy/solo")
		r.app.UsageSource = profileUsage{"agy/solo": 10, "agy/work": 99}
		r.exec(0, "agy/solo claude/work")
	})
	t.Run("healthy representative is next", func(t *testing.T) {
		r := newHandoffRig(t, accounts("solo", "work", "kelly"), "agy/solo")
		r.app.UsageSource = profileUsage{"agy/solo": 10, "agy/work": 20}
		r.exec(0, "agy/solo agy/work")
		if r.received("agy/work", "flag") != "--print" {
			t.Fatal("wrong headless argv")
		}
	})
}

func TestHandoffRankingAndEligibility(t *testing.T) {
	cfg := "default = 'claude'"
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		cfg += "\n[[tool_accounts]]\nid = 'claude/" + id + "'\nlabel = '" + id + "'\ntoken_env = 'FAKE_TOKEN'"
	}
	r := newHandoffRig(t, cfg, "claude/a", "FAKE_TOKEN=fixture")
	// a starts with the most headroom; b is cooled, c signed out, e beats d.
	r.app.UsageSource = profileUsage{"claude/a": 1, "claude/b": 2, "claude/c": 3, "claude/d": 50, "claude/e": 20}
	r.app.Probe = profileProbe{map[string]bool{"claude/a": true, "claude/b": true, "claude/d": true, "claude/e": true}}
	if r.run("cooldown", "claude/b") != 0 {
		t.Fatal(r.diag.String())
	}
	r.exec(0, "claude/a claude/e")
}

func TestHandoffPinned(t *testing.T) {
	for _, mode := range []string{"flag", "env", "config"} {
		t.Run(mode, func(t *testing.T) {
			cfg, args := "", []string{"exec", "x"}
			if mode == "config" {
				cfg = "pin = 'claude/work'"
			}
			r := newHandoffRig(t, cfg, "claude/work")
			if mode == "flag" {
				args = append([]string{"--account", "claude/work"}, args...)
			}
			if mode == "env" {
				r.app.Env = append(r.app.Env, "SB_ACCOUNT=claude/work")
			}
			r.exec(1, "claude/work", args...)
			r.says("sb: handoff is disabled for pinned runs")
			if until, _ := r.cooldown("claude/work"); until.IsZero() {
				t.Fatal("no cooldown")
			}
		})
	}
}

func TestHandoffLimitsAndDisabling(t *testing.T) {
	const all = "claude/work claude/personal codex/work"
	for _, tc := range []struct{ name, cfg, runs, note string }{
		{"default max", "", "claude/work claude/personal codex/work", "max_handoffs (2) reached"},
		{"max one", "[handoff]\nmax_handoffs = 1", "claude/work claude/personal", "max_handoffs (1) reached"},
		{"max zero", "[handoff]\nmax_handoffs = 0", "claude/work", ""},
		{"disabled", "[handoff]\nenabled = false", "claude/work", ""},
		{"no automatic cooldowns", "[cooldown]\nauto = false", "claude/work", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoffRig(t, "default = 'claude'\n"+tc.cfg, all)
			r.exec(1, tc.runs)
			if tc.note != "" {
				r.says(tc.note)
			} else if strings.Contains(r.diag.String(), "handoff") {
				t.Fatal(r.diag.String())
			}
		})
	}
}

func TestHandoffOnlyForLimitedHeadlessRuns(t *testing.T) {
	t.Run("ordinary failure", func(t *testing.T) {
		r := newHandoffRig(t, "default = 'claude'", "", "FAKE_EXIT=1")
		r.exec(1, "claude/work")
	})
	t.Run("silent failure with full usage", func(t *testing.T) {
		r := newHandoffRig(t, "default = 'claude'", "", "FAKE_EXIT=1")
		r.app.UsageSource = fillsUp{"claude/work", new(int)}
		r.exec(1, "claude/work claude/personal")
		r.says("claude/work -> claude/personal (usage_limit, resets ")
	})
	t.Run("sb run is not headless", func(t *testing.T) {
		r := newHandoffRig(t, "default = 'claude'", "claude/work")
		r.exec(1, "claude/work", "run", "x")
	})
	t.Run("interrupted", func(t *testing.T) {
		r := newHandoffRig(t, "default = 'claude'", "claude/work", "FAKE_INTERRUPT=1")
		r.exec(1, "claude/work")
	})
}

func TestHandoffDryRun(t *testing.T) {
	r := newHandoffRig(t, "default = 'claude'", "claude/work")
	if r.run("--dry-run", "exec", "x") != 0 || !strings.HasPrefix(r.out.String(), "claude/work\t") {
		t.Fatal(r.out.String(), r.diag.String())
	}
	r.says("sb: dry-run: handoffs happen only at run time")
	if len(r.runs()) != 0 {
		t.Fatal("dry-run launched")
	}
	r.noCooldownFiles()
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.statePath()), "usage-cache.json")); !os.IsNotExist(err) {
		t.Fatal("dry-run wrote the usage cache")
	}
}

func TestHandoffThroughMCP(t *testing.T) {
	r := newHandoffRig(t, "default = 'claude'", "claude/work claude/personal", "FAKE_WORK=FIXTURE-OUTPUT")
	r.app.In = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sb_exec","arguments":{"task":"x"}}}` + "\n")
	if r.run("mcp") != 0 {
		t.Fatal(r.diag.String())
	}
	var resp struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &resp); err != nil || resp.Result.IsError || len(resp.Result.Content) != 2 {
		t.Fatal(err, r.out.String())
	}
	if !strings.Contains(resp.Result.Content[0].Text, "done by codex/work") {
		t.Fatal(resp.Result.Content[0].Text)
	}
	want := `{"account":"codex/work","handoffs":[{"from":"claude/work","to":"claude/personal","kind":"usage_limit"},{"from":"claude/personal","to":"codex/work","kind":"usage_limit"}]}`
	if got := resp.Result.Content[1].Text; got != want {
		t.Fatal(got)
	}
	if !slices.Equal(r.runs(), []string{"claude/work", "claude/personal", "codex/work"}) {
		t.Fatal(r.runs())
	}
	r.assertNotPersisted("FIXTURE-OUTPUT")
}

// Run with: go test -v -run TestDemoHandoff ./...
func TestDemoHandoff(t *testing.T) {
	r := newHandoffRig(t, "default = 'claude'", "claude/work",
		"FAKE_WORK=Reading api.go...\nAdded the handler to api.go. Next: write api_test.go.")
	r.repo()
	show := func(title, text string) {
		t.Helper()
		t.Log(title)
		for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
			t.Log("    " + line)
		}
	}

	code := r.run("exec", "add a /health handler with a test")
	t.Log("$ sb exec 'add a /health handler with a test'   # fake claude/work hits its limit mid-task")
	show("stderr:", r.diag.String())
	show("stdout:", r.out.String())
	t.Logf("exit status: %d", code)
	if code != 0 || strings.Join(r.runs(), " ") != "claude/work claude/personal" {
		t.Fatal("no handoff", code, r.runs())
	}
	show("Prompt claude/personal received (claude -p <prompt>):", r.received("claude/personal", "prompt"))

	if r.run("status") != 0 {
		t.Fatal(r.diag.String())
	}
	var cooled []string
	for _, line := range strings.Split(r.out.String(), "\n") {
		if strings.HasPrefix(line, "claude\t") {
			cooled = append(cooled, line)
		}
	}
	show("$ sb status   # Claude rows", strings.Join(cooled, "\n"))
	if !strings.Contains(r.out.String(), "(auto: usage_limit, from claude output)") {
		t.Fatal("cooldown missing")
	}
}

func TestImmediateLimitRetryAndLaunchNotice(t *testing.T) {
	t.Run("exec retries original prompt", func(t *testing.T) {
		r := newHandoffRig(t, "[handoff]\ncodex_account_hop = true", "codex/work")
		r.exec(0, "codex/work codex/personal", "exec", "original prompt")
		if got := r.received("codex/personal", "prompt"); got != "original prompt" {
			t.Fatal(got)
		}
		if strings.Count(r.diag.String(), "sb: using codex/work") != 1 || r.out.String() != "done by codex/personal\n" {
			t.Fatal(r.diag.String(), r.out.String())
		}
	})
	for _, tc := range []struct {
		name, config, limited string
		args                  []string
		code                  int
		runs                  string
	}{
		{"retry", "[handoff]\ncodex_account_hop = true", "codex/work", []string{"codex", "exec", "prompt"}, 0, "codex/work codex/personal"},
		{"positional pin", "[handoff]\ncodex_account_hop = true", "codex/personal", []string{"codex", "personal", "exec", "prompt"}, 1, "codex/personal"},
		{"flag pin", "[handoff]\ncodex_account_hop = true", "codex/work", []string{"--account", "codex/work", "codex", "exec", "prompt"}, 1, "codex/work"},
		{"hop disabled", "[handoff]\ncodex_account_hop = false", "codex/work", []string{"codex", "exec", "prompt"}, 1, "codex/work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoffRig(t, tc.config, tc.limited, "FAKE_CONSUME_STDIN=1")
			r.app.In = strings.NewReader("piped input")
			r.exec(tc.code, tc.runs, tc.args...)
			if strings.Count(r.diag.String(), "sb: using ") != 1 {
				t.Fatal(r.diag.String())
			}
			if until, _ := r.cooldown(tc.limited); until.IsZero() {
				t.Fatal("missing cooldown")
			}
			if tc.code == 0 && (r.received("codex/personal", "prompt") != "prompt" || r.received("codex/personal", "stdin") != "") {
				t.Fatal("retry arguments or stdin")
			}
		})
	}
	t.Run("family output prevents retry", func(t *testing.T) {
		r := newHandoffRig(t, "[handoff]\ncodex_account_hop = true", "codex/work", "FAKE_WORK=progress")
		r.exec(1, "codex/work", "codex", "exec", "prompt")
		if r.out.String() != "progress\n" {
			t.Fatal(r.out.String())
		}
	})
}
