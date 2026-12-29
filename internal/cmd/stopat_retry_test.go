package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"switchboard/internal/usage"
)

// deadlines records how long each usage read was given, then answers 10%.
type deadlines struct {
	mu   sync.Mutex
	left map[string][]time.Duration
}

func (d *deadlines) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	at, _ := ctx.Deadline()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.left == nil {
		d.left = map[string][]time.Duration{}
	}
	d.left[tool] = append(d.left[tool], time.Until(at))
	return levels{tool + "/" + profile: 10}.Read(ctx, tool, profile)
}

// slowSources is a source with its own longer limits, like the live ones.
type slowSources struct{ *deadlines }

func (slowSources) Timeout(tool string) time.Duration {
	return map[string]time.Duration{"claude": usage.ClaudeTimeout, "agy": usage.AgyTimeout, "grok": usage.GrokTimeout}[tool]
}

func (d *deadlines) check(t *testing.T, limits map[string]time.Duration) {
	t.Helper()
	if len(d.left) == 0 {
		t.Fatal("no usage was read")
	}
	for tool, got := range d.left {
		for _, left := range got {
			// A second of slack keeps a loaded machine from failing this.
			if left > limits[tool] || left < limits[tool]-time.Second {
				t.Errorf("%s: read given %v, want %v", tool, left, limits[tool])
			}
		}
	}
}

// Every usage read that --stop-at depends on gets at least sb usage's limit,
// longer source limits stay, and nothing changes without the flag.
func TestStopAtUsageTimeouts(t *testing.T) {
	strict := map[string]time.Duration{"codex": 5 * time.Second, "claude": usage.ClaudeTimeout, "agy": usage.AgyTimeout, "grok": usage.GrokTimeout}
	plain := map[string]time.Duration{"codex": 2 * time.Second, "claude": usage.ClaudeTimeout, "agy": usage.AgyTimeout, "grok": usage.GrokTimeout}
	prompt := promptFile(t)
	for name, args := range map[string][]string{
		"family":   {"codex"},
		"pinned":   {"codex", "work"},
		"claude":   {"claude"},
		"agy":      {"agy"},
		"grok":     {"grok"},
		"routed":   {"exec", "p"},
		"headless": {"headless", "codex", "--prompt-file", prompt, "--yes"},
		"council":  {"--no-model-check", "council", "--members=codex,claude/work", "review"},
		"critic":   {"critic", "--lead", "codex", "--critic", "codex/personal", "--prompt-file", prompt},
	} {
		for flag, want := range map[string]map[string]time.Duration{"--stop-at=80": strict, "": plain} {
			// Without the flag a pin reads no usage at all.
			if flag == "" && name == "pinned" {
				continue
			}
			t.Run(name+flag, func(t *testing.T) {
				r := newHandoffRig(t, "", "")
				source := &deadlines{}
				r.app.UsageSource = slowSources{source}
				argv := args
				if flag != "" {
					argv = append([]string{flag}, args...)
				}
				// Exit status is the fake child's business; only the reads matter.
				r.run(argv...)
				source.check(t, want)
			})
		}
	}
	t.Run("handoff", func(t *testing.T) {
		r := newHandoffRig(t, hopOn, "codex/work")
		source := &deadlines{}
		r.app.UsageSource = slowSources{source}
		r.exec(0, "codex/work codex/personal", "--stop-at=80", "exec", "p")
		if len(source.left["codex"]) < 2 {
			t.Fatal("handoff read no usage", source.left)
		}
		source.check(t, strict)
	})
}

// A request refused for unknown usage, before anything ran, reads usage again.
func TestStopAtRequestRechecksUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		args          []string
		before, after levels
	}{
		"pinned":   {[]string{"--account=codex/work"}, levels{}, levels{"codex/work": 10}},
		"unpinned": {nil, levels{}, levels{"codex/work": 10}},
		// One account over the limit, one unreadable: the unread one may pass.
		"mixed": {nil, levels{"codex/work": 90, "claude/work": 90}, levels{"codex/work": 90, "claude/work": 90, "claude/personal": 10}},
	} {
		t.Run(name, func(t *testing.T) {
			r := requestRig(t)
			r.app.Env = append(r.app.Env, "CLAUDE_OAUTH_TOKEN_2=fixture")
			args := append([]string{"--stop-at", "80", "--client-request-id", "r1"}, append(tc.args, "exec", "fix bug")...)
			r.app.UsageSource = tc.before
			for range 2 {
				if code := r.run(args...); code != 3 || !strings.Contains(r.diag.String(), "usage unknown") {
					t.Fatal(code, r.diag.String())
				}
			}
			checkRuns(t, r, 0)
			r.app.UsageSource = tc.after
			if code := r.run(args...); code != 7 {
				t.Fatal(code, r.diag.String())
			}
			// Once launched, the result replays whatever usage now says.
			r.app.UsageSource = levels{}
			if code := r.run(args...); code != 7 || r.out.String() != "result\n" {
				t.Fatal(code, r.diag.String())
			}
			checkRuns(t, r, 1)
		})
	}
}

// The released request keeps its identity.
func TestStopAtRequestUnlaunchedStillDetectsReuse(t *testing.T) {
	r := requestRig(t)
	args := []string{"--stop-at", "80", "--client-request-id", "r1", "--account=codex/work", "exec", "task"}
	if r.run(args...) != 3 {
		t.Fatal(r.diag.String())
	}
	r.app.UsageSource = levels{"codex/work": 10}
	args[len(args)-1] = "different"
	if r.run(args...) != 2 || !strings.Contains(r.diag.String(), "already used") {
		t.Fatal(r.diag.String())
	}
	checkRuns(t, r, 0)
}

// Refusals that no unread account could change are replayed as before.
func TestStopAtRequestKeepsLimitRefusal(t *testing.T) {
	for name, pin := range map[string][]string{"pinned": {"--account=codex/work"}, "unpinned": nil} {
		t.Run(name, func(t *testing.T) {
			r := requestRig(t)
			r.app.Env = append(r.app.Env, "CLAUDE_OAUTH_TOKEN_2=fixture")
			args := append([]string{"--stop-at", "80", "--client-request-id", "r1"}, append(pin, "exec", "fix bug")...)
			r.app.UsageSource = levels{"codex/work": 90, "codex/personal": 90, "claude/work": 90, "claude/personal": 90}
			if r.run(args...) != 3 {
				t.Fatal(r.diag.String())
			}
			r.app.UsageSource = levels{"codex/work": 10}
			if r.run(args...) != 3 || !strings.Contains(r.diag.String(), "at 90%") {
				t.Fatal(r.diag.String())
			}
			checkRuns(t, r, 0)
		})
	}
}

// An unread sibling of a limited Codex primary is withheld whatever it reads, so
// that refusal is a limit refusal.
func TestStopAtRequestKeepsHeldCodexRefusal(t *testing.T) {
	r := requestRig(t)
	args := []string{"--stop-at", "80", "--client-request-id", "r1", "exec", "fix bug"}
	r.app.UsageSource = levels{"codex/work": 90}
	if r.run(args...) != 3 {
		t.Fatal(r.diag.String())
	}
	r.app.UsageSource = levels{"codex/work": 10}
	if r.run(args...) != 3 || !strings.Contains(r.diag.String(), "at 90%") {
		t.Fatal(r.diag.String())
	}
	checkRuns(t, r, 0)
}

// Anything that launched stays protected: a child's own exit 3, and a handoff
// that then finds only accounts with unknown usage.
func TestStopAtRequestKeepsLaunched(t *testing.T) {
	t.Run("child exits 3", func(t *testing.T) {
		r := newLimitRig(t, "", "FAKE_EXIT=3")
		r.app.UsageSource = levels{"codex/work": 10}
		args := []string{"--stop-at", "80", "--client-request-id", "r1", "--account=codex/work", "exec", "task"}
		if r.run(args...) != 3 {
			t.Fatal(r.diag.String())
		}
		first := r.diag.String()
		r.app.UsageSource = levels{}
		if r.run(args...) != 3 || r.diag.String() != first {
			t.Fatal("not replayed", r.diag.String())
		}
	})
	t.Run("handoff", func(t *testing.T) {
		r := newHandoffRig(t, hopOn, "codex/work")
		r.app.UsageSource = levels{"codex/work": 10}
		args := []string{"--stop-at", "80", "--client-request-id", "r1", "exec", "task"}
		r.exec(1, "codex/work", args...)
		r.says("skipping codex/personal: usage unknown")
		first := r.diag.String()
		r.app.UsageSource = levels{"codex/work": 10, "codex/personal": 10, "claude/work": 10}
		r.exec(1, "codex/work", args...)
		if r.diag.String() != first {
			t.Fatal("not replayed", r.diag.String())
		}
	})
}

// A successful read with no quota in it (a login-only fallback) is cached; under
// --stop-at it must not answer the recheck.
func TestStopAtRequestIgnoresCachedEmptyReading(t *testing.T) {
	r := requestRig(t)
	args := []string{"--stop-at", "80", "--client-request-id", "r1", "--account=codex/work", "exec", "task"}
	r.app.UsageSource = windows{"codex/work": {LoginOK: new(bool)}}
	if r.run(args...) != 3 {
		t.Fatal(r.diag.String())
	}
	r.app.UsageSource = levels{"codex/work": 10}
	if code := r.run(args...); code != 7 {
		t.Fatal(code, r.diag.String())
	}
	checkRuns(t, r, 1)
}

func promptFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(path, []byte("p"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
