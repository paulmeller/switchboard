package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"switchboard/internal/state"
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

// A retry of an unlaunched request cannot drop or raise the refused cap.
func TestStopAtRequestKeepsCap(t *testing.T) {
	r := requestRig(t)
	request := []string{"--client-request-id", "r1", "--account=codex/work", "exec", "task"}
	capped := func(limit string) []string { return append([]string{"--stop-at", limit}, request...) }
	path := r.app.requestPath("exec", "r1")
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	refuse := func(args []string, code int, says string) {
		t.Helper()
		if got := r.run(args...); got != code || !strings.Contains(r.diag.String(), says) {
			t.Fatal(args, got, r.diag.String())
		}
		checkRuns(t, r, 0)
	}
	rejected := func(says string, args []string) {
		t.Helper()
		before := read()
		refuse(args, 2, says)
		if read() != before {
			t.Fatal("record changed", args)
		}
	}
	refuse(capped("80"), 3, "usage unknown")
	r.app.UsageSource = levels{"codex/work": 75}
	rejected("--stop-at 80 or lower", request)
	rejected("--stop-at 80 or lower", capped("81"))
	rejected("--stop-at 80 or lower", capped("100%"))
	// A stricter cap that is refused for unknown usage becomes the cap.
	r.app.UsageSource = levels{}
	refuse(capped("70"), 3, "usage unknown")
	r.app.UsageSource = levels{"codex/work": 10}
	rejected("--stop-at 70 or lower", capped("80"))
	// Dry runs neither launch nor touch the record.
	before := read()
	if r.run(append([]string{"--dry-run"}, request...)...) != 0 || read() != before {
		t.Fatal(r.diag.String())
	}
	if code := r.run(capped("70%")...); code != 7 {
		t.Fatal(code, r.diag.String())
	}
	// A launched result replays whatever the cap.
	if code := r.run(request...); code != 7 || r.out.String() != "result\n" {
		t.Fatal(code, r.diag.String())
	}
	checkRuns(t, r, 1)
}

// A record without a cap cannot say what a retry must honour.
func TestStopAtRequestWithoutStoredCap(t *testing.T) {
	r := requestRig(t)
	args := []string{"--stop-at", "80", "--client-request-id", "r1", "--account=codex/work", "exec", "task"}
	if r.run(args...) != 3 {
		t.Fatal(r.diag.String())
	}
	path := r.app.requestPath("exec", "r1")
	var rec requestRecord
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &rec) != nil || rec.StopAt == nil || *rec.StopAt != 80 {
		t.Fatal("cap not stored", string(data))
	}
	rec.StopAt = nil
	if err := state.SaveJSON(path, rec); err != nil {
		t.Fatal(err)
	}
	r.app.UsageSource = levels{"codex/work": 10}
	for _, argv := range [][]string{args, args[2:]} {
		if r.run(argv...) != 2 || !strings.Contains(r.diag.String(), "use a new ID") {
			t.Fatal(r.diag.String())
		}
	}
	checkRuns(t, r, 0)
}

// gate holds the first usage read open until released.
type gate struct {
	once             sync.Once
	entered, release chan struct{}
}

func (g *gate) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	g.once.Do(func() {
		close(g.entered)
		<-g.release
	})
	return levels{tool + "/" + profile: 10}.Read(ctx, tool, profile)
}

// Concurrent retries of one unlaunched request launch once; the other waits on
// the request lock and replays.
func TestStopAtRequestConcurrentRetries(t *testing.T) {
	r := requestRig(t)
	args := []string{"--stop-at", "80", "--client-request-id", "r1", "--account=codex/work", "exec", "task"}
	if r.run(args...) != 3 {
		t.Fatal(r.diag.String())
	}
	g := &gate{entered: make(chan struct{}), release: make(chan struct{})}
	r.app.UsageSource = g
	codes := make(chan int, 2)
	var out [2]bytes.Buffer
	start := func(i int) {
		app := r.app
		app.Out, app.Err = &out[i], io.Discard
		go func() { codes <- app.Run(args) }()
	}
	start(0)
	select {
	case <-g.entered:
	case code := <-codes:
		t.Fatal("retry ended without reading usage", code)
	}
	start(1)
	select {
	case code := <-codes:
		t.Fatal("retry did not wait", code)
	case <-time.After(200 * time.Millisecond):
	}
	close(g.release)
	for range 2 {
		if code := <-codes; code != 7 {
			t.Fatal(code)
		}
	}
	if out[0].String() != "result\n" || out[1].String() != "result\n" {
		t.Fatal(out[0].String(), out[1].String())
	}
	checkRuns(t, r, 1)
}

// MCP sb_exec has no cap to pass, so it cannot run an unlaunched request.
func TestStopAtRequestMCPRetry(t *testing.T) {
	r := requestRig(t)
	if r.run("--stop-at", "80", "--client-request-id", "r1", "--account=codex/work", "exec", "task") != 3 {
		t.Fatal(r.diag.String())
	}
	r.app.UsageSource = levels{"codex/work": 10}
	r.app.In = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sb_exec","arguments":{"task":"task","account":"codex/work","clientRequestId":"r1"}}}` + "\n")
	if r.run("mcp") != 0 || !strings.Contains(r.out.String(), "--stop-at 80 or lower") {
		t.Fatal(r.out.String(), r.diag.String())
	}
	checkRuns(t, r, 0)
}
