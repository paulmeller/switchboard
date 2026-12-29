package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"switchboard/internal/state"
)

func requestRig(t *testing.T) *limitRig {
	r := newLimitRig(t, "[cooldown]\nauto=false")
	script := `#!/bin/sh
echo run >> "$HOME/count"
if [ "$1" = exec ] && [ "$2" = interrupt ]; then kill -TERM $$; fi
echo result
echo diagnostic >&2
exit 7
`
	r.app.Env = append(r.app.Env, "HOME="+r.home)
	for _, tool := range []string{"codex", "claude"} {
		if err := os.WriteFile(filepath.Join(strings.TrimPrefix(r.app.Env[0], "PATH="), tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func checkRuns(t *testing.T, r *limitRig, n int) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.home, "count"))
	if err != nil && !os.IsNotExist(err) || string(data) != strings.Repeat("run\n", n) {
		t.Fatalf("expected %d launches, got %q (%v)", n, data, err)
	}
}

func TestRequestReplay(t *testing.T) {
	r := requestRig(t)
	args := []string{"--client-request-id", "job:1", "--account=codex/work", "exec", "private task"}
	if r.run(append([]string{"--dry-run"}, args...)...) != 0 {
		t.Fatal(r.diag.String())
	}
	path := r.app.requestPath("exec", "job:1")
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatal("dry run created state")
	}
	if code := r.run(args...); code != 7 || r.out.String() != "result\n" || !strings.Contains(r.diag.String(), "diagnostic") {
		t.Fatalf("%d %s", code, r.diag.String())
	}
	diag := r.diag.String()
	if r.run(args...) != 7 || r.out.String() != "result\n" || r.diag.String() != diag {
		t.Fatal("replay mismatch")
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "private task") {
		t.Fatal("missing record or raw prompt")
	}
	if r.run(append([]string{"--machine=local"}, args...)...) != 2 {
		t.Fatal("changed target accepted")
	}
	args[4] = "different"
	if r.run(args...) != 2 || !strings.Contains(r.diag.String(), "already used") {
		t.Fatal(r.diag.String())
	}
	checkRuns(t, r, 1)
}

func TestRequestSignal(t *testing.T) {
	r := requestRig(t)
	for range 2 {
		if code := r.run("--client-request-id=sig", "--account=codex/work", "exec", "interrupt"); code != 128+int(syscall.SIGTERM) {
			t.Fatalf("exit %d: %s", code, r.diag.String())
		}
	}
	checkRuns(t, r, 1)
}

func TestRequestRunning(t *testing.T) {
	r := requestRig(t)
	args := []string{"exec", "--account=codex/work", "--client-request-id=x", "task"}
	if r.run(args...) != 7 {
		t.Fatal(r.diag.String())
	}
	path := r.app.requestPath("exec", "x")
	data, err := os.ReadFile(path)
	var done requestRecord
	if err != nil || json.Unmarshal(data, &done) != nil {
		t.Fatal("missing result")
	}
	running := done
	running.State, running.PID, running.ExitCode = "running", 99999999, nil
	if state.SaveJSON(path, running) != nil || r.run(args...) != 1 || !strings.Contains(r.diag.String(), "did not finish") {
		t.Fatal(r.diag.String())
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	running.PID = os.Getpid()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX) != nil || state.SaveJSON(path, running) != nil {
		t.Fatal("cannot stage active request")
	}
	result := make(chan int, 1)
	go func() { result <- r.run(args...) }()
	select {
	case <-result:
		t.Fatal("retry did not wait")
	case <-time.After(100 * time.Millisecond):
	}
	if state.SaveJSON(path, done) != nil || syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) != nil {
		t.Fatal("cannot release request")
	}
	select {
	case code := <-result:
		if code != 7 || r.out.String() != "result\n" {
			t.Fatal("missing replay")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("retry blocked")
	}
	checkRuns(t, r, 1)
}

func TestRequestFlags(t *testing.T) {
	r := requestRig(t)
	for _, id := range []string{"", "bad/", strings.Repeat("a", 129)} {
		if r.run("exec", "--client-request-id="+id, "task") != 2 {
			t.Fatalf("accepted %q", id)
		}
	}
	for _, flag := range []string{"--client-request-id=x", "--machine=local"} {
		if r.run(flag, "status") != 2 || r.run("rex", "ls", flag) != 2 {
			t.Fatal(flag)
		}
	}
	if r.run("exec", "--machine=remote.invalid", "task") != 1 || !strings.Contains(r.diag.String(), "refusing to run locally") || r.app.Probe.(*fakeProbe).calls != 0 {
		t.Fatal(r.diag.String())
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	short, _, _ := strings.Cut(host, ".")
	for _, target := range []string{"local", host, strings.ToUpper(short), ""} {
		if r.run("--machine", target, "exec", "--account=codex/work", "task") != 7 {
			t.Fatal(r.diag.String())
		}
	}
	checkRuns(t, r, 4)
}

func TestMCPRequest(t *testing.T) {
	r := requestRig(t)
	call := func(extra string) string {
		raw := json.RawMessage(`{"name":"sb_exec","arguments":{"account":"codex/work","task":"work",` + extra + `}}`)
		result, rpc := r.app.callMCPTool(CLI{}, raw)
		if rpc != nil {
			if rpc["code"] != -32602 {
				t.Fatal(rpc)
			}
			return "invalid"
		}
		b, _ := json.Marshal(result)
		return string(b)
	}
	for _, extra := range []string{`"clientRequestId":null`, `"clientRequestId":1`, `"clientRequestId":"a b"`, `"machine":false`} {
		if call(extra) != "invalid" {
			t.Fatal(extra)
		}
	}
	if got := call(`"machine":"remote.invalid"`); !strings.Contains(got, "refusing to run locally") || !strings.Contains(got, `"isError":true`) {
		t.Fatal(got)
	}
	const fields = `"clientRequestId":"m1","machine":"local"`
	if got := call(fields); got != call(fields) || !strings.Contains(got, "exit 7: result") || !strings.Contains(got, "codex/work") || !strings.Contains(got, "handoffs") || !strings.Contains(got, `"isError":true`) {
		t.Fatal(got)
	}
	checkRuns(t, r, 1)
}

func TestRexRequest(t *testing.T) {
	for _, detach := range []bool{false, true} {
		e := newRexEnv(t)
		args := []string{"--json", "rex", "run", "--repo=r", "--job=w", "--client-request-id=x"}
		want := 7
		if detach {
			want = 0
			args = append(args, "--detach")
		}
		args = append(args, "--", "echo oops; exit 7")
		if code, _, diag := e.run(append([]string{"--machine=remote.invalid"}, args...)...); code != 1 || !strings.Contains(diag, "refusing to run locally") || e.read("calls") != "" {
			t.Fatal(diag)
		}
		code, out, diag := e.run(args...)
		if code != want || !strings.Contains(out, "window_id") {
			t.Fatal(code, out, diag)
		}
		calls := e.read("calls")
		if c, o, d := e.run(args...); c != code || out != o || diag != d || calls != e.read("calls") || e.count("window new") != 1 {
			t.Fatal(c, o, d)
		}
	}
}

func TestRexRequestDryRun(t *testing.T) {
	e := newRexEnv(t)
	args := []string{"--client-request-id=x", "rex", "run", "--repo=r", "--job=w", "--detach", "--", "echo ok"}
	if code, _, diag := e.run(append([]string{"--dry-run"}, args...)...); code != 0 || e.read("calls") != "" {
		t.Fatal(code, diag)
	}
	app := App{Home: e.home}
	if _, err := os.Stat(filepath.Dir(app.requestPath("rex", "x"))); !os.IsNotExist(err) {
		t.Fatal("dry run created request state")
	}
	if code, _, diag := e.run(args...); code != 0 || e.count("window new") != 1 {
		t.Fatal(code, diag)
	}
}

func TestRexRequestDetachConflict(t *testing.T) {
	e := newRexEnv(t)
	args := []string{"--client-request-id=x", "--repo=r", "--job=w", "--", "echo ok"}
	if code, _, diag := e.run(append([]string{"rex", "run", "--detach"}, args...)...); code != 0 {
		t.Fatal(code, diag)
	}
	calls := e.read("calls")
	if code, _, diag := e.run(append([]string{"rex", "run"}, args...)...); code != 2 || !strings.Contains(diag, "already used for a different request") || calls != e.read("calls") {
		t.Fatal(code, diag)
	}
}
