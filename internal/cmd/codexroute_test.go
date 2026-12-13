package cmd

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"switchboard/internal/classifier"
	"switchboard/internal/provider"
	"switchboard/internal/usage"
)

const (
	hopOn       = "[handoff]\ncodex_account_hop = true\n"
	hopOff      = "[handoff]\ncodex_account_hop = false\n"
	heldSibling = "Codex primary limited; other Codex accounts not used (codex_account_hop off)"
)

// holdCodexPrimary opts a test config out of Codex account hopping, unless the
// config already says which it wants.
func holdCodexPrimary(config string) string {
	switch {
	case strings.Contains(config, "codex_account_hop"):
		return config
	case strings.Contains(config, "[handoff]"):
		return strings.Replace(config, "[handoff]", "[handoff]\ncodex_account_hop = false", 1)
	}
	return config + "\n" + hopOff
}

// routeApp is a temp HOME with every account signed in and fake usage, with the
// listed accounts cooled through `sb cooldown` on that temporary state.
func routeApp(t *testing.T, config string, src usage.Source, cooled ...string) (App, *bytes.Buffer) {
	t.Helper()
	var out, diag bytes.Buffer
	a := App{
		Home: t.TempDir(), Out: &out, Err: &diag, Probe: &fakeProbe{signed: true}, UsageSource: src,
		Env: []string{writeConfig(t, holdCodexPrimary(config)), "SB_CLASSIFIER_PROVIDER=off"},
		Execute: func(string, []string, []string) (int, error) {
			t.Error("dry-run launched")
			return 1, nil
		},
	}
	for _, id := range cooled {
		if a.Run([]string{"cooldown", id, "--duration", "1h"}) != 0 {
			t.Fatal(diag.String())
		}
	}
	return a, &diag
}

// picks checks which account a dry run selects; "" means exit 3.
func picks(t *testing.T, a App, want string, args ...string) map[string]any {
	t.Helper()
	code, result := dryResult(t, a, args...)
	wantCode := 0
	if want == "" {
		wantCode = 3
	}
	if code != wantCode || account(result) != want {
		t.Fatalf("%v: exit %d picked %q, want %q", args, code, account(result), want)
	}
	return result
}

func skipped(result map[string]any) map[string]string {
	out := map[string]string{}
	for _, v := range result["candidates"].([]any) {
		c := v.(map[string]any)
		if why, ok := c["skipped"].(string); ok {
			out[c["account"].(string)] = why
		}
	}
	return out
}

var taskCommands = [][]string{{"fix bug"}, {"run", "fix bug"}, {"exec", "fix bug"}, {"classify", "fix bug"}}

func TestCodexRouteCooledPrimary(t *testing.T) {
	off, _ := routeApp(t, "", usage.Unsupported{}, "codex/work")
	on, _ := routeApp(t, hopOn, usage.Unsupported{}, "codex/work")
	for _, args := range taskCommands {
		result := picks(t, off, "claude/work", args...)
		if got := skipped(result); got["codex/personal"] != heldSibling || got["codex/work"] != "" {
			t.Fatal("candidates not explained", got)
		}
		if got := skipped(picks(t, on, "codex/personal", args...)); len(got) != 0 {
			t.Fatal("skipped with hop on", got)
		}
	}
	picks(t, on, "codex/personal", "codex")
}

func TestCodexRouteExhaustedPrimary(t *testing.T) {
	five := func(used float64) usage.Data {
		return usage.Data{Source: "fake", ObservedAt: weekly(0).ObservedAt, Five: &used}
	}
	for name, work := range map[string]usage.Data{"weekly at the cap": weekly(95), "weekly full": weekly(100), "five hour": five(97)} {
		t.Run(name, func(t *testing.T) {
			src := &toolUsage{rows: map[string]usage.Data{"codex/work": work, "codex/personal": weekly(10)}}
			off, _ := routeApp(t, "", src)
			result := picks(t, off, "claude/work", "fix bug")
			if got := skipped(result); got["codex/personal"] != heldSibling || got["codex/work"] != "Codex primary exhausted (codex_account_hop off)" {
				t.Fatal("candidates not explained", got)
			}
			on, _ := routeApp(t, hopOn, src)
			picks(t, on, "codex/personal", "fix bug")
			picks(t, on, "codex/personal", "codex")
		})
	}
	// With nowhere else to go, neither Codex account is used and sb says why.
	src := &toolUsage{rows: map[string]usage.Data{"codex/work": weekly(99), "codex/personal": weekly(10)}}
	a, diag := routeApp(t, "", src)
	picks(t, a, "", "codex")
	a.Probe = profileProbe{map[string]bool{"codex/work": true, "codex/personal": true}}
	picks(t, a, "", "fix bug")
	if strings.Count(diag.String(), "codex_account_hop is off") != 2 {
		t.Fatal(diag.String())
	}
}

func TestCodexRouteHealthyPrimaryUnchanged(t *testing.T) {
	for name, config := range map[string]string{"off": "", "on": hopOn} {
		t.Run(name, func(t *testing.T) {
			src := &toolUsage{rows: map[string]usage.Data{"codex/work": weekly(60), "codex/personal": weekly(10)}}
			a, _ := routeApp(t, config, src)
			for _, args := range [][]string{{"fix bug"}, {"codex"}} {
				picks(t, a, "codex/personal", args...)
			}
			// Unknown usage does not make the primary limited.
			a, _ = routeApp(t, config, &toolUsage{rows: map[string]usage.Data{"codex/personal": weekly(10)}})
			picks(t, a, "codex/personal", "fix bug")
			// A limited sibling does not affect the primary.
			a, _ = routeApp(t, config, usage.Unsupported{}, "codex/personal")
			for _, args := range [][]string{{"fix bug"}, {"codex"}} {
				picks(t, a, "codex/work", args...)
			}
		})
	}
}

func TestCodexRouteSignedOutPrimary(t *testing.T) {
	signed := profileProbe{map[string]bool{"codex/personal": true, "claude/work": true}}
	for name, probe := range map[string]App{"signed out": {Probe: signed}, "unknown login": {Probe: unknownPrimary{}}} {
		t.Run(name, func(t *testing.T) {
			for _, config := range []string{"", hopOn} {
				a, _ := routeApp(t, config, usage.Unsupported{})
				a.Probe = probe.Probe
				for _, args := range append([][]string{{"codex"}}, taskCommands...) {
					picks(t, a, "codex/personal", args...)
				}
				// Codex stays among the classifier's choices.
				var offered []string
				a.Env, a.Classifier = a.Env[:1], recordingClassifier{&offered}
				picks(t, a, "codex/personal", "fix bug")
				if !slices.Contains(offered, "codex") {
					t.Fatal(offered)
				}
			}
			// A cooldown still counts when the primary is also signed out.
			a, _ := routeApp(t, "", usage.Unsupported{}, "codex/work")
			a.Probe = probe.Probe
			picks(t, a, "claude/work", "fix bug")
			picks(t, a, "", "codex")
		})
	}
}

// The primary is whichever Codex account is configured first.
func TestCodexRoutePrimaryFollowsConfigOrder(t *testing.T) {
	config := "[[tool_accounts]]\nid = 'codex/personal'\nlabel = 'p'\n[[tool_accounts]]\nid = 'codex/work'\nlabel = 'w'\n[[tool_accounts]]\nid = 'codex/client'\nlabel = 'c'\n"
	a, _ := routeApp(t, config, usage.Unsupported{}, "codex/personal")
	got := skipped(picks(t, a, "claude/work", "fix bug"))
	if got["codex/work"] != heldSibling || got["codex/client"] != heldSibling {
		t.Fatal(got)
	}
	a, _ = routeApp(t, config, usage.Unsupported{}, "codex/work")
	picks(t, a, "codex/personal", "fix bug")
}

func TestCodexRoutePinsUnaffected(t *testing.T) {
	for _, mode := range []string{"flag", "env", "toml", "positional", "family flag"} {
		t.Run(mode, func(t *testing.T) {
			config := ""
			if mode == "toml" {
				config = "pin = 'codex/personal'\n"
			}
			a, _ := routeApp(t, config, forbiddenUsage{t}, "codex/work")
			args := []string{"fix bug"}
			switch mode {
			case "flag":
				args = []string{"--account", "codex/personal", "fix bug"}
			case "env":
				a.Env = append(a.Env, "SB_ACCOUNT=codex/personal")
			case "positional":
				args = []string{"codex", "personal"}
			case "family flag":
				args = []string{"--account", "codex/personal", "codex"}
			}
			picks(t, a, "codex/personal", args...)
		})
	}
}

type recordingClassifier struct{ offered *[]string }

func (r recordingClassifier) Choose(ctx context.Context, task string, eligible []string, floor float64) classifier.Result {
	*r.offered = eligible
	return choiceClassifier{"codex"}.Choose(ctx, task, eligible, floor)
}

func TestCodexRouteClassifierChoice(t *testing.T) {
	var offered []string
	// A cooled primary keeps Codex out of the classifier's choices.
	a, _ := routeApp(t, "", usage.Unsupported{}, "codex/work")
	a.Env, a.Classifier = a.Env[:1], recordingClassifier{&offered}
	result := picks(t, a, "claude/work", "fix bug")
	if strings.Contains(strings.Join(offered, " "), "codex") || result["source"] != "rules" {
		t.Fatal(offered, result["why"])
	}
	// Exhaustion is only known after the choice, so selection falls through.
	a, _ = routeApp(t, "", &toolUsage{rows: map[string]usage.Data{"codex/work": weekly(99)}})
	a.Env, a.Classifier = a.Env[:1], recordingClassifier{&offered}
	result = picks(t, a, "claude/work", "fix bug")
	if result["why"] != "rules: fallback from codex (no eligible capacity)" {
		t.Fatal(result["why"])
	}
}

func TestCodexRouteDoesNotWidenFallback(t *testing.T) {
	onlyOthers := profileProbe{map[string]bool{"codex/work": true, "codex/personal": true, "grok/cli": true, "agy/personal": true}}
	a, _ := routeApp(t, "", forbiddenUsage{t}, "codex/work")
	a.Probe = onlyOthers
	picks(t, a, "", "fix bug") // neither metered grok nor Antigravity
	a, _ = routeApp(t, "allow_metered_fallback = true\n", usage.Unsupported{}, "codex/work")
	a.Probe = onlyOthers
	picks(t, a, "grok/cli", "fix bug")

	pool := "default = 'agy'\n[[tool_accounts]]\nid = 'agy/work'\nlabel = 'w'\nquota_pool = 'shared'\n[[tool_accounts]]\nid = 'agy/kelly'\nlabel = 'k'\nquota_pool = 'shared'\n"
	for name, config := range map[string]string{"off": pool, "on": pool + hopOn} {
		t.Run(name, func(t *testing.T) {
			src := &toolUsage{rows: map[string]usage.Data{"agy/work": weekly(99), "agy/kelly": weekly(0)}}
			a, _ := routeApp(t, config, src, "codex/work", "claude/work", "claude/personal")
			if name == "on" {
				picks(t, a, "codex/personal", "fix bug")
			} else {
				picks(t, a, "", "fix bug")
			}
			picks(t, a, "", "agy")
		})
	}
}

// Real (fake-binary) launches: `sb exec` and MCP sb_exec start the same pick.
func TestCodexRouteExecAndMCP(t *testing.T) {
	r := newHandoffRig(t, "", "")
	if r.run("cooldown", "codex/work", "--duration", "1h") != 0 {
		t.Fatal(r.diag.String())
	}
	r.exec(0, "claude/work")
	resp := mcpExec(t, r, `{"task":"fix bug"}`)
	if !strings.Contains(resp, "done by claude/work") || strings.Contains(strings.Join(r.runs(), " "), "codex") {
		t.Fatal(resp)
	}
}

// A job that has hit no Codex limit follows the primary rule when it hands off.
func TestCodexRouteHandoffTarget(t *testing.T) {
	const claude = "claude/work claude/personal"
	const note = "(Codex primary codex/work is limited, so no Codex account is used: [handoff] codex_account_hop is off)"
	for _, limit := range []string{"cooled", "exhausted"} {
		for _, hop := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s hop=%v", limit, hop), func(t *testing.T) {
				config := "default = 'claude'\n"
				if hop {
					config += hopOn
				}
				r := newHandoffRig(t, config, claude)
				if limit == "exhausted" {
					r.app.UsageSource = profileUsage{"codex/work": 99, "codex/personal": 10}
				} else if r.run("cooldown", "codex/work", "--duration", "1h") != 0 {
					t.Fatal(r.diag.String())
				}
				if hop {
					r.exec(0, claude+" codex/personal")
					return
				}
				r.exec(1, claude)
				r.says("sb: handoff stopped: no eligible account to continue from claude/personal " + note)
			})
		}
	}
	t.Run("moves on to the next family", func(t *testing.T) {
		r := newHandoffRig(t, "default = 'claude'\nallow_metered_fallback = true", claude)
		if r.run("cooldown", "codex/work", "--duration", "1h") != 0 {
			t.Fatal(r.diag.String())
		}
		r.exec(0, claude+" grok/cli")
	})
	t.Run("signed-out primary is not limited", func(t *testing.T) {
		r := newHandoffRig(t, "default = 'claude'", claude)
		r.app.Probe = profileProbe{map[string]bool{"claude/work": true, "claude/personal": true, "codex/personal": true}}
		r.exec(0, claude+" codex/personal")
	})
}

// Run with: go test -v -run TestDemoCodexRouteOptIn ./...
func TestDemoCodexRouteOptIn(t *testing.T) {
	run := func(label, config, want string, args ...string) {
		t.Helper()
		a, diag := routeApp(t, config, usage.Unsupported{}, "codex/work")
		out := a.Out.(*bytes.Buffer)
		out.Reset()
		code := a.Run(args)
		first, _, _ := strings.Cut(out.String(), "\n")
		fields := strings.Split(first, "\t")
		if code != 0 || len(fields) < 7 || fields[0] != want {
			t.Fatalf("exit %d, want %s: %s%s", code, want, out.String(), diag.String())
		}
		command := "sb " + strings.Join(args[:len(args)-1], " ") + ` "` + args[len(args)-1] + `"`
		t.Logf("%s", label)
		t.Logf("  $ %s", command)
		t.Logf("    account: %s   reason: %s", fields[0], fields[5])
		if why := skipped(picks(t, a, want, args[1:]...))["codex/personal"]; why != "" {
			t.Logf("    codex/personal skipped: %s", why)
		}
	}
	t.Log("codex/work is on cooldown (sb cooldown codex/work --duration 1h); default = \"codex\"")
	run("setting off (default):", "", "claude/work", "--dry-run", "fix bug")
	run("setting on (codex_account_hop = true):", hopOn, "codex/personal", "--dry-run", "fix bug")
	run("pin, setting off:", "", "codex/personal", "--dry-run", "--account", "codex/personal", "fix bug")
}

type unknownPrimary struct{}

func (unknownPrimary) Status(ctx context.Context, s provider.Spec) provider.Status {
	if s.ID() == "codex/work" {
		return provider.Status{Account: s.Account}
	}
	return (&fakeProbe{signed: true}).Status(ctx, s)
}

func mcpExec(t *testing.T, r *handoffRig, arguments string) string {
	t.Helper()
	r.app.In = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sb_exec","arguments":` + arguments + `}}` + "\n")
	if r.run("mcp") != 0 {
		t.Fatal(r.diag.String())
	}
	return r.out.String()
}
