package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"switchboard/internal/usage"
)

// windows is a fake usage source with full control of each account's reading.
type windows map[string]usage.Data

func (w windows) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	d, ok := w[tool+"/"+profile]
	if !ok {
		return (usage.Unsupported{}).Read(ctx, tool, profile)
	}
	d.Source, d.ObservedAt = "fake", time.Now()
	return d, nil
}

// Unknown usage never launches under --stop-at, on any command, real or dry.
func TestStopAtUnknownNeverLaunches(t *testing.T) {
	prompt := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(prompt, []byte("p"), 0o600); err != nil {
		t.Fatal(err)
	}
	headless := func(args ...string) []string {
		return append(append([]string{"headless"}, args...), "--prompt-file", prompt, "--yes")
	}
	for name, args := range map[string][]string{
		"claude":               {"claude"},
		"claude pinned":        {"claude", "work"},
		"codex":                {"codex"},
		"codex pinned":         {"codex", "work"},
		"codex --account":      {"--account", "codex/work", "codex"},
		"agy":                  {"agy"},
		"agy pinned":           {"agy", "personal"},
		"grok":                 {"grok"},
		"grok pinned":          {"grok", "cli"},
		"bare task":            {"fix bug"},
		"run":                  {"run", "fix bug"},
		"exec":                 {"exec", "fix bug"},
		"exec pinned":          {"--account", "codex/work", "exec", "fix bug"},
		"exec with request id": {"--client-request-id", "r1", "exec", "fix bug"},
		"headless":             headless("codex"),
		"headless pinned":      headless("claude", "work"),
	} {
		for _, dry := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				r := newHandoffRig(t, "", "")
				argv := append([]string{"--stop-at", "80"}, args...)
				if dry {
					argv = append([]string{"--dry-run"}, argv...)
				}
				r.exec(3, "", argv...)
				r.says("usage unknown")
				if r.out.Len() != 0 {
					t.Fatal(r.out.String())
				}
			})
		}
	}
}

func TestStopAtKnownWindows(t *testing.T) {
	low, high := 10.0, 90.0
	for _, tc := range []struct {
		name string
		data usage.Data
		code int
		says string
	}{
		{"weekly only", usage.Data{Weekly: &low}, 0, ""},
		{"five hour only", usage.Data{Five: &low}, 0, ""},
		{"one known window over", usage.Data{Five: &high}, 3, "is at 90%"},
		{"blocked without windows", usage.Data{LoginOK: new(bool), Blocked: usage.BlockedCredits}, 3, "is at 100%"},
		{"reset times only", usage.Data{WeeklyReset: new(string)}, 3, "usage unknown"},
		{"login only", usage.Data{LoginOK: new(bool)}, 3, "usage unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.data.WeeklyReset != nil {
				*tc.data.WeeklyReset = time.Now().Add(time.Hour).Format(time.RFC3339)
			}
			r := newLimitRig(t, "")
			r.app.UsageSource = windows{"codex/work": tc.data}
			if code := r.run("--stop-at", "80", "--dry-run", "codex", "work"); code != tc.code || !strings.Contains(r.diag.String(), tc.says) {
				t.Fatal(code, r.diag.String())
			}
		})
	}
}

func TestUnknownUsageStillLaunchesWithoutStopAt(t *testing.T) {
	for _, args := range [][]string{{"codex"}, {"codex", "work"}, {"exec", "p"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			r := newHandoffRig(t, "default = 'codex'", "")
			r.exec(0, "codex/work", args...)
			if strings.Contains(r.diag.String(), "--stop-at") {
				t.Fatal(r.diag.String())
			}
		})
	}
}

// Routing reads Antigravity and Grok only when needed, so --stop-at must read
// them before calling their usage unknown.
func TestStopAtReadsFallbackFamily(t *testing.T) {
	r := newLimitRig(t, "default = 'codex'\nallow_metered_fallback = true", "CLAUDE_OAUTH_TOKEN_2=fixture")
	r.app.UsageSource = levels{"grok/cli": 10}
	if r.run("--stop-at", "80", "--dry-run", "run", "fix bug") != 0 || !strings.HasPrefix(r.out.String(), "grok/cli") {
		t.Fatal(r.out.String(), r.diag.String())
	}
	for _, id := range []string{"codex/work", "codex/personal", "claude/work", "claude/personal"} {
		if !strings.Contains(r.diag.String(), "skipping "+id+": usage unknown") {
			t.Error("missing", id, r.diag.String())
		}
	}
}

// Unknown usage is not a limit: exit 3 must not blame the Codex primary.
func TestStopAtUnknownCodexNote(t *testing.T) {
	r := newLimitRig(t, "")
	if r.run("--stop-at", "80", "--dry-run", "codex") != 3 || strings.Contains(r.diag.String(), "is limited") {
		t.Fatal(r.diag.String())
	}
	r.app.UsageSource = levels{"codex/work": 90}
	if r.run("--stop-at", "80", "--dry-run", "codex") != 3 || !strings.Contains(r.diag.String(), "Codex primary codex/work is limited") {
		t.Fatal(r.diag.String())
	}
}

func TestStopAtUnknownFailoverAndHandoff(t *testing.T) {
	// Family launch: the sibling with unknown usage is not a failover target.
	r := newLimitRig(t, hopOn, "FAKE_EXIT=1", "FAKE_STDERR=ERROR: Your workspace is out of credits. Add credits to continue.")
	r.app.UsageSource = levels{"codex/work": 10}
	if r.run("--stop-at", "80", "codex", "--", "exec", "p") != 1 {
		t.Fatal(r.diag.String())
	}
	for _, want := range []string{"skipping codex/personal: usage unknown", "no eligible codex account to fail over to"} {
		if !strings.Contains(r.diag.String(), want) {
			t.Error("missing", want, r.diag.String())
		}
	}
}

// sb exec and headless handoffs skip unknown accounts too.
func TestStopAtUnknownHandoff(t *testing.T) {
	prompt := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(prompt, []byte("p"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		known levels
		args  []string
		code  int
		runs  string
		says  []string
	}{
		{"skips to known", levels{"codex/work": 10, "claude/work": 10}, []string{"exec", "p"}, 0, "codex/work claude/work", []string{"skipping codex/personal: usage unknown"}},
		{"none known", levels{"codex/work": 10}, []string{"exec", "p"}, 1, "codex/work", []string{"skipping claude/work: usage unknown", "handoff stopped: no eligible account"}},
		{"headless", levels{"codex/work": 10}, []string{"headless", "codex", "--prompt-file", prompt, "--yes"}, 1, "codex/work", []string{"skipping codex/personal: usage unknown", "handoff stopped: no eligible account"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoffRig(t, hopOn, "codex/work")
			r.app.UsageSource = tc.known
			r.exec(tc.code, tc.runs, append([]string{"--stop-at", "80"}, tc.args...)...)
			for _, want := range tc.says {
				r.says(want)
			}
		})
	}
}

func TestStopAtUnknownCouncil(t *testing.T) {
	r := councilRig(t, "echo ok")
	r.app.UsageSource = levels{"codex/work": 10}
	rep := runCouncilJSON(t, r, 0, "--members=codex/work,claude/work,agy,grok/cli", "review")
	if rep.Succeeded != 4 {
		t.Fatal("without --stop-at every member runs", rep)
	}
	for _, tool := range []string{"codex", "claude", "agy", "grok"} {
		if err := os.Remove(filepath.Join(r.home, tool+".started")); err != nil {
			t.Fatal(err)
		}
	}
	for _, dry := range []bool{false, true} {
		args := []string{"--stop-at", "80", "--json", "--no-model-check", "council", "--members=claude/work,agy,grok/cli", "review"}
		if dry {
			args = append([]string{"--dry-run"}, args...)
		}
		if code := r.run(args...); code != 3 || strings.Count(r.out.String(), `"status":"no_eligible_account"`) != 3 || strings.Count(r.out.String(), "usage unknown") != 3 {
			t.Fatal(code, r.out.String(), r.diag.String())
		}
	}
	for _, tool := range []string{"codex", "claude", "agy", "grok"} {
		if _, err := os.Stat(filepath.Join(r.home, tool+".started")); !os.IsNotExist(err) {
			t.Fatal("launched on unknown usage:", tool)
		}
	}
	// A known member still runs beside a refused one.
	rep = runCouncilJSON(t, r, 0, "--members=codex/work,claude/work", "--timeout=5s", "review")
	if r.run("--stop-at", "80", "--json", "--no-model-check", "council", "--members=codex/work,claude/work", "review") != 0 {
		t.Fatal(r.diag.String())
	}
	if !strings.Contains(r.out.String(), `"succeeded":1,"failed":1`) {
		t.Fatal(r.out.String())
	}
}

// The offline preview uses cached status quota, and refuses without it.
func TestStopAtCouncilPreviewCache(t *testing.T) {
	r := newLimitRig(t, "")
	r.app.UsageSource = levels{"codex/work": 10}
	if r.run("status", "--refresh") != 0 {
		t.Fatal(r.diag.String())
	}
	r.app.UsageSource = nil
	for _, args := range [][]string{
		{"council", "--members=codex/work", "review"},
		{"council", "--members=codex", "review"},
	} {
		if r.run(append([]string{"--dry-run", "--stop-at", "80"}, args...)...) != 0 || !strings.Contains(r.diag.String(), "reads usage only from local caches") {
			t.Fatal(args, r.out.String(), r.diag.String())
		}
	}
	if r.run("--dry-run", "--stop-at", "80", "council", "--members=codex/personal", "review") != 3 || !strings.Contains(r.out.String(), "usage unknown") {
		t.Fatal(r.out.String(), r.diag.String())
	}
}

func TestStopAtUnknownCritic(t *testing.T) {
	prompt := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(prompt, []byte("p"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ lead, reviewer, known, says string }{
		{"codex/work", "claude/work", "claude/work", "lead: --stop-at 80%: pinned account codex/work: usage unknown"},
		{"codex/work", "claude/work", "codex/work", "critic: --stop-at 80%: pinned account claude/work: usage unknown"},
		{"codex", "claude", "claude/work", "codex/work: usage unknown"},
	} {
		for _, dry := range []bool{false, true} {
			t.Run(tc.lead+" "+tc.known, func(t *testing.T) {
				r := newHandoffRig(t, "", "")
				r.app.UsageSource = levels{tc.known: 10}
				args := []string{"--stop-at", "80", "critic", "--lead", tc.lead, "--critic", tc.reviewer, "--prompt-file", prompt}
				if dry {
					args = append([]string{"--dry-run"}, args...)
					// The preview's login state comes from the status cache only.
					if r.run("status", "--refresh") != 0 {
						t.Fatal(r.diag.String())
					}
				}
				r.exec(3, "", args...)
				r.says(tc.says)
			})
		}
	}
}

func TestStopAtRejectedByNonLaunchCommands(t *testing.T) {
	for _, args := range [][]string{
		{"mcp"},
		{"acp"},
		{"rex", "run", "--repo", "r", "--job", "j", "--", "true"},
		{"pick", "codex"},
		{"classify", "fix bug"},
		{"login", "codex/work"},
	} {
		r := newLimitRig(t, "")
		if code := r.run(append([]string{"--stop-at", "80"}, args...)...); code != 2 {
			t.Errorf("%v: exit %d %s", args, code, r.diag.String())
		}
	}
}
