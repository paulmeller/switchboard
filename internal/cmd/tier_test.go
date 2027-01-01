package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"switchboard/internal/usage"
)

// reading is a usage source entry: weekly percent used, then optionally the
// hours until the weekly reset.
func reading(used float64, resetIn ...float64) usage.Data {
	d := usage.Data{Weekly: &used}
	if len(resetIn) > 0 {
		at := time.Now().Add(time.Duration(resetIn[0] * float64(time.Hour))).Format(time.RFC3339)
		d.WeeklyReset = &at
	}
	return d
}

// claudeReading adds Claude's separate Fable week.
func claudeReading(used, fable float64) usage.Data {
	d := reading(used)
	d.Extra = map[string]any{"fable_weekly_used_pct": fable}
	return d
}

type tierCase struct {
	name   string
	config string
	usage  windows
	args   []string
	// account is "" when nothing may launch (exit 3).
	account, used, model string
	downgrades           int
}

const (
	claudeOnly     = "[[tool_accounts]]\nid = 'claude/work'\nmodels = ['claude-opus-5-5', 'claude-haiku-5-5']\n"
	emptyCritical  = "[tiers.critical]\nclaude = ''\ncodex = ''\nagy = ''\n"
	emptyNormal    = "[tiers.normal]\nclaude = ''\ncodex = ''\nagy = ''\n"
	claudeCritical = "[tiers.critical]\ncodex = ''\nagy = ''\n"
	claudeNormal   = "[tiers.normal]\ncodex = ''\nagy = ''\n"
	tierOn         = "tier_routing = true\n"
)

func TestTierSelection(t *testing.T) {
	room := windows{"codex/work": reading(10), "claude/work": claudeReading(20, 20), "agy/personal": reading(30)}
	for _, tc := range []tierCase{
		// Each tier picks its own models, on the account with the most room.
		{"top", "", room, []string{"--tier", "top", "run", "x"}, "codex/work", "top", "gpt-6.3-astra", 0},
		{"critical", "", room, []string{"--tier", "critical", "run", "x"}, "codex/work", "critical", "gpt-6.2-sol", 0},
		{"normal", "", room, []string{"--tier", "normal", "run", "x"}, "codex/work", "normal", "gpt-6.1-terra", 0},
		{"chore", "", room, []string{"--tier", "chore", "run", "x"}, "codex/work", "chore", "gpt-6-luna", 0},
		{"bare task", "", room, []string{"--tier", "chore", "fix the tests"}, "codex/work", "chore", "gpt-6-luna", 0},
		{"critical on claude", "", windows{"claude/work": reading(10), "codex/work": reading(50)}, []string{"--tier", "critical", "exec", "x"}, "claude/work", "critical", "claude-opus-5-5", 0},
		{"normal on claude", "", windows{"claude/work": reading(10)}, []string{"--tier", "normal", "exec", "x"}, "claude/work", "normal", "claude-sonnet-5-5", 0},
		{"chore on claude", "", windows{"claude/work": reading(10)}, []string{"--tier", "chore", "exec", "x"}, "claude/work", "chore", "claude-haiku-5-5", 0},
		{"critical on agy", "", windows{"agy/personal": reading(10), "codex/work": reading(50)}, []string{"--tier", "critical", "exec", "x"}, "agy/personal", "critical", "gemini-4-neon-high", 0},
		{"normal on agy", "", windows{"agy/personal": reading(10)}, []string{"--tier", "normal", "exec", "x"}, "agy/personal", "normal", "gemini-helium-high", 0},
		{"no chore on agy", "", windows{"agy/personal": reading(1), "claude/work": reading(70)}, []string{"--tier", "chore", "exec", "x"}, "claude/work", "chore", "claude-haiku-5-5", 0},
		{"rules and default do not apply", "default = 'claude'\n", room, []string{"--tier", "normal", "run", "x"}, "codex/work", "normal", "gpt-6.1-terra", 0},
		{"table override", "[tiers.normal]\ncodex = 'gpt-custom'\n", room, []string{"--tier", "normal", "run", "x"}, "codex/work", "normal", "gpt-custom", 0},
		{"configured model list", claudeOnly, windows{"claude/work": reading(1), "claude/personal": reading(50)}, []string{"--tier", "normal", "claude"}, "claude/personal", "normal", "claude-sonnet-5-5", 0},

		// The soonest reset with room left comes first, across tools.
		{"soonest reset", "", windows{"codex/work": reading(10, 100), "claude/work": reading(70, 3), "agy/personal": reading(60, 5)}, []string{"--tier", "critical", "run", "x"}, "claude/work", "critical", "claude-opus-5-5", 0},
		{"soonest reset is over the cut", "", windows{"codex/work": reading(40, 100), "claude/work": reading(85, 1), "agy/personal": reading(60, 5)}, []string{"--tier", "critical", "run", "x"}, "agy/personal", "critical", "gemini-4-neon-high", 0},

		// The cut is 80%, inclusive, unless configured or given.
		{"79.9% stays", "", windows{"codex/work": reading(79.9)}, []string{"--tier", "normal", "run", "x"}, "codex/work", "normal", "gpt-6.1-terra", 0},
		{"80% moves off", "", windows{"codex/work": reading(80), "claude/work": reading(79)}, []string{"--tier", "normal", "run", "x"}, "claude/work", "normal", "claude-sonnet-5-5", 0},
		{"--stop-at wins", "", windows{"codex/work": reading(90)}, []string{"--stop-at", "95", "--tier", "normal", "run", "x"}, "codex/work", "normal", "gpt-6.1-terra", 0},
		{"configured cut", "tier_stop_at_pct = 50\n", windows{"codex/work": reading(60), "claude/work": reading(49)}, []string{"--tier", "normal", "run", "x"}, "claude/work", "normal", "claude-sonnet-5-5", 0},
		{"unknown usage is not used", "", windows{"claude/work": reading(79)}, []string{"--tier", "normal", "run", "x"}, "claude/work", "normal", "claude-sonnet-5-5", 0},

		// Downgrades go one tier at a time and end in exit 3.
		{"critical to normal", claudeCritical, windows{"claude/work": reading(85), "codex/work": reading(10)}, []string{"--tier", "critical", "run", "x"}, "codex/work", "normal", "gpt-6.1-terra", 1},
		{"critical to chore", claudeCritical + claudeNormal, windows{"claude/work": reading(85), "codex/work": reading(10)}, []string{"--tier", "critical", "run", "x"}, "codex/work", "chore", "gpt-6-luna", 2},
		{"normal to chore", claudeNormal, windows{"claude/work": reading(85), "codex/work": reading(10)}, []string{"--tier", "normal", "run", "x"}, "codex/work", "chore", "gpt-6-luna", 1},
		{"emptied tiers", emptyCritical + emptyNormal, windows{"claude/work": reading(10)}, []string{"--tier", "critical", "run", "x"}, "claude/work", "chore", "claude-haiku-5-5", 2},
		{"top to critical", "", windows{"claude/work": claudeReading(30, 90), "codex/work": reading(85)}, []string{"--tier", "top", "run", "x"}, "claude/work", "critical", "claude-opus-5-5", 1},
		{"chore exhausted", "", windows{"claude/work": claudeReading(85, 1), "codex/work": reading(80)}, []string{"--tier", "chore", "run", "x"}, "", "", "", 0},

		// Lower tiers never reach up to top, however much room it has.
		{"critical never enters top", "", windows{"claude/work": claudeReading(85, 1), "codex/work": reading(80)}, []string{"--tier", "critical", "run", "x"}, "", "", "", 0},
		{"emptied critical never enters top", emptyCritical, windows{"claude/work": claudeReading(10, 1)}, []string{"--tier", "critical", "run", "x"}, "claude/work", "normal", "claude-sonnet-5-5", 1},
		{"config default is normal", tierOn, windows{"claude/work": claudeReading(10, 1)}, []string{"run", "x"}, "claude/work", "normal", "claude-sonnet-5-5", 0},

		// The Fable week and the normal week do not mask each other.
		{"fable spent, claude fine", "", windows{"claude/work": claudeReading(10, 100)}, []string{"--tier", "critical", "claude"}, "claude/work", "critical", "claude-opus-5-5", 0},
		{"claude spent, fable fine", "", windows{"claude/work": claudeReading(95, 10)}, []string{"--tier", "top", "claude"}, "claude/work", "top", "claude-fable-5-2", 0},
		{"fable spent drops to opus", "", windows{"claude/work": claudeReading(10, 80)}, []string{"--tier", "top", "claude"}, "claude/work", "critical", "claude-opus-5-5", 1},
		{"fable unread drops to opus", "", windows{"claude/work": reading(10)}, []string{"--tier", "top", "claude"}, "claude/work", "critical", "claude-opus-5-5", 1},
		{"most fable room wins", "", windows{"claude/work": claudeReading(1, 60), "claude/personal": claudeReading(95, 20)}, []string{"--tier", "top", "claude"}, "claude/personal", "top", "claude-fable-5-2", 0},

		// A model the user names is kept, with the right pool and no downgrade.
		{"named model", "", room, []string{"--tier", "critical", "claude", "--", "--model", "claude-haiku-5-5", "-p", "x"}, "claude/work", "", "claude-haiku-5-5", 0},
		{"named model, config default", tierOn, room, []string{"codex", "--", "exec", "-m", "gpt-6-luna", "x"}, "codex/work", "", "gpt-6-luna", 0},
		{"named codex config model", tierOn, room, []string{"codex", "--", "-c", "model=\"gpt-x\"", "exec", "x"}, "codex/work", "", "gpt-x", 0},
		{"named fable uses its pool", "", windows{"claude/work": claudeReading(95, 10)}, []string{"--tier", "normal", "claude", "--", "--model", "claude-fable-5-2"}, "claude/work", "", "claude-fable-5-2", 0},
		{"named fable is not downgraded", "", windows{"claude/work": claudeReading(10, 95)}, []string{"--tier", "normal", "claude", "--", "--model", "claude-fable-5-2"}, "", "", "", 0},

		// Pins keep their account; the tier picks the model.
		{"positional pin", "", room, []string{"--tier", "critical", "claude", "work"}, "claude/work", "critical", "claude-opus-5-5", 0},
		{"--account pin", "", room, []string{"--account", "claude/personal", "--tier", "chore", "run", "x"}, "claude/personal", "chore", "claude-haiku-5-5", 0},
		{"config pin", "pin = 'codex/personal'\n", room, []string{"--tier", "critical", "run", "x"}, "codex/personal", "critical", "gpt-6.2-sol", 0},
		{"pin ignores the default cut", "", windows{"claude/work": reading(90)}, []string{"--tier", "normal", "claude", "work"}, "claude/work", "normal", "claude-sonnet-5-5", 0},
		{"pin under --stop-at", "", windows{"claude/work": reading(90)}, []string{"--stop-at", "80", "--tier", "normal", "claude", "work"}, "", "", "", 0},
		{"pin drops from fable to opus", "", windows{"claude/work": claudeReading(10, 90)}, []string{"--stop-at", "80", "--tier", "top", "claude", "work"}, "claude/work", "critical", "claude-opus-5-5", 1},
		{"pinned agy has no top", "", room, []string{"--tier", "top", "agy", "personal"}, "agy/personal", "critical", "gemini-4-neon-high", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLimitRig(t, tc.config)
			r.app.UsageSource = tc.usage
			code := r.run(append([]string{"--json", "--dry-run"}, tc.args...)...)
			if tc.account == "" {
				if code != 3 || r.out.Len() != 0 {
					t.Fatal(code, r.out.String(), r.diag.String())
				}
				return
			}
			var got struct {
				Tool, Profile, Model string
				Tier                 string
				Used                 *string `json:"tier_used"`
				Downgrades           []string
			}
			if code != 0 || json.Unmarshal(r.out.Bytes(), &got) != nil {
				t.Fatal(code, r.out.String(), r.diag.String())
			}
			used := ""
			if got.Used != nil {
				used = *got.Used
			}
			if got.Tool+"/"+got.Profile != tc.account || used != tc.used || got.Model != tc.model || len(got.Downgrades) != tc.downgrades {
				t.Fatalf("got %s %q %q, downgrades %q", got.Tool+"/"+got.Profile, used, got.Model, got.Downgrades)
			}
			// Every downgrade is also visible on stderr.
			for _, v := range got.Downgrades {
				if !strings.Contains(v, "downgraded to") || !strings.Contains(r.diag.String(), "sb: "+v+"\n") {
					t.Fatal("hidden downgrade", v, r.diag.String())
				}
			}
			// Nothing launched, and no state written.
			r.noCooldownFiles()
		})
	}
}

func TestTierPlainOutput(t *testing.T) {
	r := newLimitRig(t, claudeCritical)
	r.app.UsageSource = windows{"claude/work": reading(85), "codex/work": reading(10)}
	if r.run("--dry-run", "--tier", "critical", "run", "x") != 0 {
		t.Fatal(r.diag.String())
	}
	line, _, _ := strings.Cut(r.out.String(), "\n")
	if !strings.HasPrefix(line, "codex/work\t") || !strings.HasSuffix(line, "\ttier=critical\ttier_used=normal\tmodel=gpt-6.1-terra") {
		t.Fatal(line)
	}
	if !strings.Contains(r.diag.String(), "sb: tier critical: no eligible account under 80% (claude/work at 85%, claude/personal: usage unknown); downgraded to normal") {
		t.Fatal(r.diag.String())
	}
}

// The documented way to see a downgrade works without any usage reading.
func TestTierDowngradeExample(t *testing.T) {
	r := newLimitRig(t, "")
	example := filepath.Join("..", "..", "docs", "examples", "tier-downgrade.toml")
	if code := r.run("--config", example, "--no-log", "--dry-run", "--tier", "critical", "claude", "work"); code != 0 {
		t.Fatal(code, r.diag.String())
	}
	if want := "claude/work\tpinned account; usage selection bypassed\ttier=critical\ttier_used=normal\tmodel=claude-sonnet-5-5\n"; r.out.String() != want {
		t.Fatal(r.out.String())
	}
	if !strings.Contains(r.diag.String(), "sb: tier critical: no model for claude; downgraded to normal\n") {
		t.Fatal(r.diag.String())
	}
}

// What the child really receives, in an argv form its CLI accepts.
func TestTierLaunchArgv(t *testing.T) {
	prompt := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(prompt, []byte("p"), 0o600); err != nil {
		t.Fatal(err)
	}
	defaults := "[[tool_accounts]]\nid = 'codex/work'\ndefault_args = ['--model', 'gpt-old']\n"
	for _, tc := range []struct {
		name, config string
		args         []string
		account      string
		argv         string
	}{
		{"claude exec", "", []string{"--account", "claude/work", "--tier", "critical", "exec", "x"}, "claude/work", "--model claude-opus-5-5 -p x"},
		{"codex exec", "", []string{"--account", "codex/work", "--tier", "critical", "exec", "x"}, "codex/work", "exec -m gpt-6.2-sol x"},
		{"agy exec", "", []string{"--account", "agy/personal", "--tier", "normal", "exec", "x"}, "agy/personal", "--model gemini-helium-high --print x"},
		{"codex family", "", []string{"--tier", "chore", "codex", "work", "--", "exec", "x"}, "codex/work", "exec -m gpt-6-luna x"},
		{"codex prompt", "", []string{"--tier", "chore", "codex", "work", "--", "fix it"}, "codex/work", "-m gpt-6-luna fix it"},
		{"codex review", "", []string{"--tier", "chore", "codex", "work", "--", "review"}, "codex/work", "review -c model=gpt-6-luna"},
		{"default model replaced", defaults, []string{"--tier", "chore", "codex", "work", "--", "exec", "x"}, "codex/work", "exec --model gpt-6-luna x"},
		{"headless", "", []string{"--tier", "critical", "headless", "claude", "work", "--prompt-file", prompt}, "claude/work", "--model claude-opus-5-5 -p"},
		{"headless named model", "", []string{"--tier", "critical", "headless", "claude", "work", "--model", "claude-haiku-5-5", "--prompt-file", prompt}, "claude/work", "-p --model claude-haiku-5-5"},
		{"named model untouched", tierOn, []string{"claude", "work", "--", "--model", "claude-haiku-5-5", "-p", "x"}, "claude/work", "--model claude-haiku-5-5 -p x"},
		{"config default", tierOn, []string{"claude", "work", "--", "-p", "x"}, "claude/work", "--model claude-sonnet-5-5 -p x"},
		{"management command untouched", tierOn, []string{"claude", "work", "--", "mcp", "list"}, "claude/work", "mcp list"},
		{"version untouched", tierOn, []string{"codex", "work", "--", "--version"}, "codex/work", "--version"},
		{"grok untouched", tierOn, []string{"grok", "cli", "--", "-p", "x"}, "grok/cli", "-p x"},
		// No --tier and no config: exactly the old argv.
		{"off exec", "", []string{"--account", "claude/work", "exec", "x"}, "claude/work", "-p x"},
		{"off family", "", []string{"codex", "work", "--", "exec", "x"}, "codex/work", "exec x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoffRig(t, tc.config, "")
			r.exec(0, tc.account, tc.args...)
			if got := strings.Join(strings.Fields(r.received(tc.account, "argv")), " "); got != tc.argv {
				t.Fatalf("argv %q, want %q", got, tc.argv)
			}
		})
	}
}

// Without --tier or tier_routing nothing about a run changes.
func TestTierOffKeepsBehaviour(t *testing.T) {
	use := windows{"codex/work": reading(90), "claude/work": reading(10)}
	r := newLimitRig(t, "default = 'codex'")
	r.app.UsageSource = use
	for _, args := range [][]string{{"run", "x"}, {"codex"}} {
		// 90% is over the tier cut but under the usual 95%.
		if r.run(append([]string{"--json", "--dry-run"}, args...)...) != 0 || !strings.Contains(r.out.String(), `"profile":"work"`) || !strings.Contains(r.out.String(), `"tool":"codex"`) {
			t.Fatal(r.out.String(), r.diag.String())
		}
		if strings.Contains(r.out.String(), "tier") || strings.Contains(r.out.String(), "model") || strings.Contains(r.diag.String(), "tier") {
			t.Fatal(r.out.String(), r.diag.String())
		}
	}
	if r.run("--dry-run", "codex") != 0 || r.out.String() != "codex/work\tmost headroom: 10% left\n" {
		t.Fatal(r.out.String())
	}
}

func TestTierHandoff(t *testing.T) {
	use := windows{"claude/work": claudeReading(10, 10), "codex/work": reading(40), "agy/personal": reading(50)}
	t.Run("stays in the tier", func(t *testing.T) {
		r := newHandoffRig(t, "", "claude/work")
		r.app.UsageSource = use
		r.exec(0, "claude/work codex/work", "--tier", "critical", "exec", "x")
		if argv := r.received("codex/work", "argv"); !strings.Contains(argv, "gpt-6.2-sol") {
			t.Fatal(argv)
		}
		r.says("using codex/work (tier=critical tier_used=critical model=gpt-6.2-sol)")
		last := r.decisions()[1]
		if last.Tier != "critical" || last.TierUsed != "critical" || last.Model != "gpt-6.2-sol" {
			t.Fatal(last)
		}
	})
	t.Run("drops a tier, never up", func(t *testing.T) {
		r := newHandoffRig(t, claudeCritical, "claude/work")
		r.app.UsageSource = use
		r.exec(0, "claude/work codex/work", "--tier", "critical", "exec", "x")
		r.says("downgraded to normal")
		if argv := r.received("codex/work", "argv"); !strings.Contains(argv, "gpt-6.1-terra") {
			t.Fatal(argv)
		}
	})
	// A Fable limit must not take the account's other models away.
	t.Run("fable limit keeps opus", func(t *testing.T) {
		r := newHandoffRig(t, "", "", "FAKE_FABLE_LIMITED=claude/work")
		r.app.UsageSource = windows{"claude/work": claudeReading(10, 10)}
		r.exec(0, "claude/work claude/work", "--tier", "top", "exec", "x")
		r.says("hit its Fable limit; no cooldown set")
		if argv := r.received("claude/work", "argv"); !strings.Contains(argv, "claude-opus-5-5") {
			t.Fatal(argv)
		}
		r.noCooldownFiles()
	})
	t.Run("family launch", func(t *testing.T) {
		r := newHandoffRig(t, "", "", "FAKE_FABLE_LIMITED=claude/work")
		r.app.UsageSource = windows{"claude/work": claudeReading(10, 10)}
		r.exec(0, "claude/work claude/work", "--tier", "top", "claude", "--", "-p", "x")
		if argv := r.received("claude/work", "argv"); !strings.Contains(argv, "claude-opus-5-5") {
			t.Fatal(argv)
		}
	})
	t.Run("untiered fable limit still cools the account", func(t *testing.T) {
		r := newHandoffRig(t, "", "", "FAKE_FABLE_LIMITED=claude/work")
		r.exec(1, "claude/work", "claude", "work", "--", "--model", "claude-fable-5-2", "-p", "x")
		if until, _ := r.cooldown("claude/work"); until.IsZero() {
			t.Fatal("no cooldown")
		}
	})
}

// A real run caches the Fable reading, and a later dry run uses it.
func TestTierFableCached(t *testing.T) {
	r := newHandoffRig(t, "", "")
	r.app.UsageSource = windows{"claude/work": claudeReading(95, 10)}
	r.exec(0, "claude/work", "--tier", "top", "claude", "--", "-p", "x")
	r.app.UsageSource = windows{}
	if r.run("--dry-run", "--tier", "top", "claude") != 0 || !strings.Contains(r.out.String(), "model=claude-fable-5-2") {
		t.Fatal(r.out.String(), r.diag.String())
	}
}

func TestTierInvalid(t *testing.T) {
	prompt := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(prompt, []byte("p"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		config string
		args   []string
	}{
		{"", []string{"--tier", "best", "run", "x"}},
		{"", []string{"--tier", "top", "status"}},
		{"", []string{"--tier", "top", "classify", "x"}},
		{"", []string{"--tier", "top", "council", "x"}},
		{"", []string{"--tier", "top", "critic", "--prompt-file", prompt}},
		{"", []string{"--tier", "normal", "grok"}},
		{"", []string{"--tier", "normal", "--account", "grok/cli", "run", "x"}},
		{"", []string{"--tier", "normal", "codex", "--", "login", "status"}},
		{"[[acp_harnesses]]\nname = 'pi'\ncommand = ['pi']\n", []string{"--tier", "normal", "headless", "pi", "--prompt-file", prompt}},
		{"[tiers.best]\nclaude = 'x'\n", []string{"--dry-run", "run", "x"}},
		{"[tiers.top]\ngrok = 'x'\n", []string{"--dry-run", "run", "x"}},
		{"[tiers.top]\nclaude = 'a b'\n", []string{"--dry-run", "run", "x"}},
		{"tier_stop_at_pct = 0\n", []string{"--dry-run", "run", "x"}},
		{"tier_stop_at_pct = 101\n", []string{"--dry-run", "run", "x"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			r := newHandoffRig(t, tc.config, "")
			if code := r.run(tc.args...); code != 2 || len(r.runs()) != 0 {
				t.Errorf("%q: exit %d %s", tc.config, code, r.diag.String())
			}
		})
	}
}

// A request ID belongs to one tier: the same task at another tier is another
// request, and IDs used before tiers existed still match.
func TestTierRequestID(t *testing.T) {
	r := newHandoffRig(t, "", "")
	r.app.UsageSource = windows{"codex/work": reading(10)}
	id := []string{"--client-request-id", "r1"}
	r.exec(0, "codex/work", slices.Concat(id, []string{"--tier", "normal", "exec", "x"})...)
	r.exec(0, "codex/work", slices.Concat(id, []string{"--tier", "normal", "exec", "x"})...)
	r.exec(2, "codex/work", slices.Concat(id, []string{"--tier", "chore", "exec", "x"})...)
}
