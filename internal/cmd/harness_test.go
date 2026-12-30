package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"switchboard/internal/decision"
	"switchboard/internal/jobs"
	"switchboard/internal/usage"
)

// fakeHarness is a minimal ACP agent. It records its argv, environment and the
// lines it receives, and can ask permission or misbehave.
const fakeHarness = `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_RECORD/argv"
/usr/bin/env > "$FAKE_RECORD/env"
recv() { IFS= read -r line || exit 0; printf '%s\n' "$line" >> "$FAKE_RECORD/in"; }
recv
echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
recv
echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s1"}}'
recv
if [ -n "$FAKE_PERMISSION" ]; then
  echo '{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t"},"options":[{"optionId":"yes","kind":"allow_once","name":"Allow"}]}}'
  recv
fi
if [ -n "$FAKE_HANG" ]; then
  /bin/sh -c 'trap "" TERM; exec /bin/sleep 60' &
  echo $! > "$FAKE_RECORD/pid"
  recv
  exec /bin/sleep 60
fi
if [ -n "$FAKE_FAIL" ]; then
  echo "ERROR: Your workspace is out of credits. Add credits to continue." >&2
  exit 1
fi
printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"harness reply"}}}}\n'
printf '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"%s"}}\n' "${FAKE_STOP:-end_turn}"
`

type harnessRig struct {
	*limitRig
	record, work, prompt, script string
}

func newHarnessRig(t *testing.T, extra string, env ...string) harnessRig {
	t.Helper()
	record, work, dir := t.TempDir(), t.TempDir(), t.TempDir()
	script := filepath.Join(dir, "fake-acp")
	if err := os.WriteFile(script, []byte(fakeHarness), 0o700); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(dir, "prompt")
	if err := os.WriteFile(prompt, []byte("do the secret thing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("[[acp_harnesses]]\nname='pi'\ncommand=['%s','a b','$(touch pwned)',';', '*']\n%s", script, extra)
	r := newLimitRig(t, config, append([]string{"FAKE_RECORD=" + record}, env...)...)
	return harnessRig{r, record, work, prompt, script}
}

func (r harnessRig) headless(extra ...string) int {
	args := append(slices.Clone(extra), "headless", "pi", "--cwd", r.work, "--prompt-file", r.prompt)
	return r.run(args...)
}

func (r harnessRig) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.record, name))
	return string(b)
}

func (r harnessRig) launched() bool { return r.read("argv") != "" }

func (r harnessRig) decisions() []decision.Decision {
	r.t.Helper()
	d, err := decision.Read(decision.Path(r.home, ""))
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func TestHarnessHeadlessRun(t *testing.T) {
	r := newHarnessRig(t, "[[tool_accounts]]\nid='claude/x'\nlabel='x'\ntoken_env='MY_CLAUDE_TOKEN'",
		"MY_CLAUDE_TOKEN=fixture-x", "SB_WEBHOOK_SECRET=fixture-hook", "SB_ACTIVE_ACCOUNT=claude/work", "KEEP=yes")
	if code := r.headless(); code != 0 || r.out.String() != "harness reply\n" {
		t.Fatal(code, r.out.String(), r.diag.String())
	}
	// Argv reaches the program as written: nothing is read by a shell.
	if got := r.read("argv"); got != "a b\n$(touch pwned)\n;\n*\n" {
		t.Fatalf("argv %q", got)
	}
	if _, err := os.Stat(filepath.Join(r.work, "pwned")); !os.IsNotExist(err) {
		t.Fatal("a shell ran")
	}
	env := r.read("env")
	for _, secret := range []string{"CLAUDE_OAUTH_TOKEN_1", "MY_CLAUDE_TOKEN", "SB_WEBHOOK_SECRET", "SB_ACTIVE_ACCOUNT"} {
		if strings.Contains(env, secret+"=") {
			t.Fatal("harness got " + secret)
		}
	}
	if !strings.Contains(env, "KEEP=yes") || !strings.Contains(r.read("in"), "do the secret thing") {
		t.Fatal("environment or prompt lost")
	}
	if !strings.Contains(r.diag.String(), "using ACP harness pi (usage unknown)") || !strings.Contains(r.diag.String(), "without --yes") {
		t.Fatal(r.diag.String())
	}
	d := r.decisions()
	if len(d) != 1 || d[0].Family != "pi" || d[0].Account != "" || d[0].Label != nil || d[0].ExitCode == nil || *d[0].ExitCode != 0 || *d[0].Task != "" {
		t.Fatalf("%+v", d)
	}
	// A harness decision has no account, so it cannot become a routing label.
	if code := r.run("feedback", "last", "--ok"); code != 2 {
		t.Fatal(code)
	}
	local, err := jobs.Load(r.app.jobsPath())
	if err != nil || len(local.Jobs) != 1 || local.Jobs[0].State != "ok" || local.Jobs[0].Job != "headless" {
		t.Fatal(local, err)
	}
}

func TestHarnessPermissionNeedsYes(t *testing.T) {
	for _, yes := range []bool{false, true} {
		r := newHarnessRig(t, "", "FAKE_PERMISSION=1")
		args := []string{"headless", "pi", "--cwd", r.work, "--prompt-file", r.prompt}
		want, note := `"outcome":{"outcome":"cancelled"}`, "refused 1 permission request"
		if yes {
			args = append(args, "--yes")
			want, note = `"optionId":"yes","outcome":"selected"`, "approved 1 permission request"
		}
		if code := r.run(args...); code != 0 {
			t.Fatal(code, r.diag.String())
		}
		if !strings.Contains(r.read("in"), want) || !strings.Contains(r.diag.String(), note) {
			t.Fatal(r.read("in"), r.diag.String())
		}
		if !yes && strings.Contains(r.read("in"), "selected") {
			t.Fatal("approved without --yes")
		}
	}
}

func TestHarnessDryRun(t *testing.T) {
	r := newHarnessRig(t, "")
	if code := r.headless("--dry-run", "--json"); code != 0 {
		t.Fatal(code, r.diag.String())
	}
	var got struct {
		Tool     string   `json:"tool"`
		Via      string   `json:"prompt_via"`
		File     string   `json:"prompt_file"`
		CWD      string   `json:"cwd"`
		Command  []string `json:"command"`
		Bypassed bool     `json:"approvals_bypassed"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Tool != "pi" || got.Via != "acp" || got.File != r.prompt || got.CWD != r.work || got.Command[0] != r.script || len(got.Command) != 5 || got.Bypassed {
		t.Fatalf("%+v", got)
	}
	if code := r.headless("--dry-run"); code != 0 || !strings.HasPrefix(r.out.String(), "pi\tcd ") || strings.Contains(r.out.String(), "secret thing") {
		t.Fatal(code, r.out.String())
	}
	if r.launched() {
		t.Fatal("dry run launched")
	}
	if _, err := os.Stat(r.app.jobsPath()); !os.IsNotExist(err) {
		t.Fatal("dry run recorded a job")
	}
}

func TestHarnessStopAtRefuses(t *testing.T) {
	r := newHarnessRig(t, "")
	for _, extra := range [][]string{{"--stop-at", "97"}, {"--stop-at=100%", "--dry-run"}} {
		if code := r.headless(extra...); code != 3 || !strings.Contains(r.diag.String(), "ACP harness pi: usage unknown") || r.out.Len() != 0 {
			t.Fatal(extra, code, r.diag.String())
		}
	}
	if r.launched() {
		t.Fatal("launched under --stop-at")
	}
}

func TestHarnessRefusals(t *testing.T) {
	r := newHarnessRig(t, "")
	base := []string{"headless", "pi", "--prompt-file", r.prompt}
	for _, args := range [][]string{
		append(slices.Clone(base), "--model", "m"),
		{"headless", "pi", "work", "--prompt-file", r.prompt},
		append([]string{"--account", "claude/work"}, base...),
		append([]string{"--tag", "t"}, base...),
		append([]string{"--client-request-id", "x"}, base...),
		append(slices.Clone(base), "--cwd", "/no/such/dir"),
		{"headless", "pi"},
		{"headless", "pi", "--prompt-file", "/no/such/file"},
		{"headless", "nothere", "--prompt-file", r.prompt},
		append(slices.Clone(base), "--webhook-url", "ftp://x"),
		// Harnesses are not part of any other launch or routing surface.
		{"--account", "pi", "exec", "task"},
		{"--account", "pi/cli", "exec", "task"},
		{"pick", "pi"},
		{"models", "pi"},
		{"login", "pi"},
		{"cooldown", "pi"},
		{"council", "--members", "pi", "task"},
		{"critic", "--lead", "pi", "--critic", "claude", "--prompt-file", r.prompt},
	} {
		if code := r.run(args...); code != 2 {
			t.Fatal(args, code, r.diag.String())
		}
	}
	if r.launched() {
		t.Fatal("a refused request launched")
	}
}

func TestHarnessNeverRoutedOrHandedOff(t *testing.T) {
	// Nothing else is eligible and metered fallback is on: still not the harness.
	r := newHarnessRig(t, "")
	body, err := os.ReadFile(r.cfg)
	if err != nil || os.WriteFile(r.cfg, append([]byte("allow_metered_fallback=true\n"), body...), 0o600) != nil {
		t.Fatal("config")
	}
	r.app.Probe = &fakeProbe{}
	if code := r.run("--dry-run", "use pi for this"); code != 3 {
		t.Fatal(code, r.diag.String())
	}
	if code := r.run("exec", "use pi for this"); code != 3 || r.launched() {
		t.Fatal(code, r.diag.String())
	}

	// A harness that reports a limit and fails is not retried elsewhere and sets
	// no cooldown.
	r = newHarnessRig(t, "", "FAKE_FAIL=1")
	if code := r.headless(); code != 1 || r.out.Len() != 0 || strings.Contains(r.diag.String(), "handoff") {
		t.Fatal(code, r.out.String(), r.diag.String())
	}
	r.noCooldownFiles()
	if d := r.decisions(); len(d) != 1 || *d[0].ExitCode != 1 {
		t.Fatal(d)
	}
}

// Every built-in account in the chain hits a limit; the job ends there.
func TestHarnessNeverHandedOffTo(t *testing.T) {
	config := "[handoff]\nmax_handoffs=10\n[[acp_harnesses]]\nname='pi'\ncommand=['/no/such/pi']"
	h := newHandoffRig(t, config, "codex/work claude/work claude/personal")
	code := h.run("exec", "do it")
	diag := h.diag.String()
	if code == 0 || !strings.Contains(diag, "handoff 1/10") || !strings.Contains(diag, "no eligible account") || strings.Contains(diag, "pi ") {
		t.Fatal(code, diag)
	}
}

func TestHarnessStopReasonAndTimeout(t *testing.T) {
	r := newHarnessRig(t, "", "FAKE_STOP=max_tokens")
	if code := r.headless(); code != 1 || !strings.Contains(r.diag.String(), "stopped early: max_tokens") {
		t.Fatal(code, r.diag.String())
	}
	r = newHarnessRig(t, "timeout='700ms'", "FAKE_HANG=1")
	if code := r.headless(); code != 1 || !strings.Contains(r.diag.String(), "timed out after 700ms") {
		t.Fatal(code, r.diag.String())
	}
	if !strings.Contains(r.read("in"), "session/cancel") {
		t.Fatal("no cancel")
	}
	descendantGone(t, r.read("pid"))
}

func TestHarnessMissingCommandAndDoctor(t *testing.T) {
	r := newHarnessRig(t, "[[acp_harnesses]]\nname='absent'\ncommand=['~/no-such-agent']")
	r.app.UsageSource = usage.Unsupported{}
	if code := r.run("headless", "absent", "--prompt-file", r.prompt); code != 1 || !strings.Contains(r.diag.String(), "harness absent: command not found") {
		t.Fatal(code, r.diag.String())
	}
	r.run("--json", "doctor")
	var got struct {
		Checks []struct {
			Check string `json:"check"`
			OK    bool   `json:"ok"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, v := range got.Checks {
		found[v.Check] = v.OK
	}
	if ok, has := found["harness pi command"]; !has || !ok {
		t.Fatal(got)
	}
	if ok, has := found["harness absent command"]; !has || ok {
		t.Fatal(got)
	}
}

// Every top-level command must be unavailable as a harness name.
func TestHarnessNamesCannotShadowCommands(t *testing.T) {
	r := newHarnessRig(t, "")
	if code := r.run("--json", "schema"); code != 0 {
		t.Fatal(r.diag.String())
	}
	var schema struct {
		Commands struct {
			Children []struct {
				Name string `json:"name"`
			} `json:"children"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &schema); err != nil || len(schema.Commands.Children) == 0 {
		t.Fatal(err)
	}
	for _, command := range schema.Commands.Children {
		if err := os.WriteFile(r.cfg, []byte("[[acp_harnesses]]\nname='"+command.Name+"'\ncommand=['a']"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := r.run("doctor"); code != 2 || !strings.Contains(r.diag.String(), "built-in tool or sb command") {
			t.Fatal(command.Name, code, r.diag.String())
		}
	}
}

func descendantGone(t *testing.T, text string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil {
		t.Fatal("no descendant pid")
	}
	for range 100 {
		stat, e := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if syscall.Kill(pid, 0) != nil || (e == nil && strings.Contains(string(stat), ") Z ")) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("descendant survived")
}

// TestHelperSB runs sb as its own process for the tests that need one: a real
// signal target, and a real sb acp server to drive.
func TestHelperSB(t *testing.T) {
	home := os.Getenv("SB_HELPER_HOME")
	if home == "" {
		t.Skip("helper process only")
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	app := &App{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Home: home, Env: os.Environ(), Probe: &fakeProbe{signed: true}, UsageSource: usage.Unsupported{}}
	os.Exit(app.Run(args))
}

func TestHarnessSignalTearsDown(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			r := newHarnessRig(t, "", "FAKE_HANG=1")
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			child := exec.Command(self, "-test.run=^TestHelperSB$", "--", "headless", "pi", "--cwd", r.work, "--prompt-file", r.prompt)
			child.Env = append(slices.Clone(r.app.Env), "SB_HELPER_HOME="+r.home)
			var diag bytes.Buffer
			child.Stderr = &diag
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = child.Process.Kill() }()
			for i := 0; r.read("pid") == ""; i++ {
				if i > 500 {
					t.Fatal("harness never started: " + diag.String())
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := child.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			_ = child.Wait()
			if code := child.ProcessState.ExitCode(); code != 128+int(sig) {
				t.Fatal(code, diag.String())
			}
			descendantGone(t, r.read("pid"))
			if !strings.Contains(r.read("in"), "session/cancel") {
				t.Fatal("no cancel")
			}
		})
	}
}

// The outbound client drives sb's own ACP server over a fake CLI: initialize,
// session/new, session/prompt, streamed output and a clean exit.
func TestHarnessDrivesSBACP(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	inner := newHandoffRig(t, "", "")
	config := filepath.Join(t.TempDir(), "outer.toml")
	body := fmt.Sprintf("[[acp_harnesses]]\nname='sbacp'\ncommand=['%s','-test.run=^TestHelperSB$','--','--no-log','--account','claude/work','acp']\n[classifier]\nprovider='off'\n", self)
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(prompt, []byte("hello through ACP"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Harnesses do not get sb's Claude token variables, so the inner server's
	// claude/work signs in from a config directory.
	innerConfig := filepath.Join(t.TempDir(), "inner.toml")
	if err := os.WriteFile(innerConfig, []byte(fmt.Sprintf("[[tool_accounts]]\nid='claude/work'\nconfig_dir='%s'\n[classifier]\nprovider='off'\n", t.TempDir())), 0o600); err != nil {
		t.Fatal(err)
	}
	app := inner.app
	var out, diag bytes.Buffer
	app.Out, app.Err = &out, &diag
	app.Env = slices.DeleteFunc(slices.Clone(app.Env), func(v string) bool { return strings.HasPrefix(v, "SB_CONFIG=") })
	app.Env = append(app.Env, "SB_CONFIG="+innerConfig, "SB_HELPER_HOME="+inner.home)
	if code := app.Run([]string{"--config", config, "--no-log", "headless", "sbacp", "--prompt-file", prompt}); code != 0 {
		t.Fatal(code, diag.String())
	}
	if out.String() != "done by claude/work\n" || !strings.Contains(inner.received("claude/work", "prompt"), "hello through ACP") {
		t.Fatal(out.String(), diag.String())
	}
}
