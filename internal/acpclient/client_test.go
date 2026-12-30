package acpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake agent when FAKE_AGENT names a behaviour.
func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_AGENT"); mode != "" {
		fakeAgent(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeAgent records every line it receives in FAKE_LOG.
func fakeAgent(mode string) {
	log, _ := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 4<<20)
	recv := func() bool {
		if !in.Scan() {
			return false
		}
		fmt.Fprintf(log, "%s\n", in.Text())
		return true
	}
	say := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	chunk := func(kind, text string) {
		b, _ := json.Marshal(text)
		say(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":%q,"content":{"type":"text","text":%s}}}}`, kind, b)
	}
	// A descendant that ignores SIGTERM and holds the agent's pipes open.
	child := func() {
		c := exec.Command("/bin/sh", "-c", "trap '' TERM; exec /bin/sleep 60")
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		if c.Start() == nil {
			_ = os.WriteFile(os.Getenv("FAKE_LOG")+".pid", []byte(strconv.Itoa(c.Process.Pid)), 0o600)
		}
	}
	forever := func() {
		for recv() {
		}
		time.Sleep(time.Minute)
	}

	recv() // initialize
	switch mode {
	case "silent":
		child()
		forever()
	case "exit":
		fmt.Fprintln(os.Stderr, "boom")
		os.Exit(7)
	case "version":
		say(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":9}}`)
		return
	case "auth":
		say(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`)
		recv()
		say(`{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"Authentication required"}}`)
		return
	case "rpcerror":
		say(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"bad\u001b[31m%s"}}`, strings.Repeat("x", 500))
		return
	case "huge":
		say("%s", strings.Repeat("x", 9000))
		forever()
	}
	say("starting up, not JSON")
	say(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`)
	recv() // session/new
	say(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s1"}}`)
	recv() // session/prompt
	switch mode {
	case "ok", "linger":
		fmt.Fprintln(os.Stderr, "agent log")
		chunk("agent_thought_chunk", "secret thought")
		chunk("agent_message_chunk", "hello ")
		say(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","content":[{"type":"diff"}]}}}`)
		say(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"other","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"not ours"}}}}`)
		chunk("agent_message_chunk", "world")
		say(`{"jsonrpc":"2.0","id":99,"result":{}}`)
		say(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
		if mode == "linger" {
			child()
			signal.Ignore(syscall.SIGTERM)
			forever()
		}
	case "permission":
		for i, options := range []string{
			`[{"optionId":"always","kind":"allow_always","name":"a"},{"optionId":"once","kind":"allow_once","name":"b"},{"optionId":"no","kind":"reject_once","name":"c"}]`,
			`[{"optionId":"always","kind":"allow_always","name":"a"}]`,
			`[{"optionId":"no","kind":"reject_once","name":"c"}]`,
		} {
			say(`{"jsonrpc":"2.0","id":"p%d","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t"},"options":%s}}`, i, options)
			recv()
		}
		say(`{"jsonrpc":"2.0","id":"p3","method":"session/request_permission","params":{"sessionId":"other","options":[{"optionId":"once","kind":"allow_once"}]}}`)
		recv()
		say(`{"jsonrpc":"2.0","id":7,"method":"fs/read_text_file","params":{"path":"/etc/hostname"}}`)
		recv()
		say(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	case "refusal":
		say(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"refusal"}}`)
	case "hang":
		child()
		chunk("agent_message_chunk", "working")
		forever()
	case "flood":
		for {
			chunk("agent_message_chunk", strings.Repeat("y", 4096))
		}
	}
}

func options(t *testing.T, mode string) (Options, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "log")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Options{
		Command: []string{self}, Dir: t.TempDir(), Prompt: "do it",
		Env:   []string{"FAKE_AGENT=" + mode, "FAKE_LOG=" + log, "GOCOVERDIR=" + t.TempDir()},
		Grace: 100 * time.Millisecond, ClientName: "test", ClientVersion: "1",
	}, log
}

func received(t *testing.T, log string) string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// gone fails unless the fake agent's descendant was killed.
func gone(t *testing.T, log string) {
	t.Helper()
	b, err := os.ReadFile(log + ".pid")
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if syscall.Kill(pid, 0) != nil || zombie(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("descendant survived teardown")
}

// A killed orphan can stay a zombie until init reaps it.
func zombie(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return err == nil && strings.Contains(string(b), ") Z ")
}

func TestRunStreamsMessageText(t *testing.T) {
	o, log := options(t, "ok")
	var out, stderr bytes.Buffer
	var notes []string
	o.Out, o.Stderr, o.Notify = &out, &stderr, func(s string) { notes = append(notes, s) }
	result, err := Run(context.Background(), o)
	if err != nil || result.StopReason != StopEndTurn {
		t.Fatal(result, err)
	}
	if out.String() != "hello world\n" || stderr.String() != "agent log\n" || len(notes) != 1 {
		t.Fatalf("%q %q %q", out.String(), stderr.String(), notes)
	}
	got := received(t, log)
	for _, want := range []string{
		`"method":"initialize"`, `"protocolVersion":1`,
		`"clientCapabilities":{"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false}`,
		`"method":"session/new","params":{"cwd":` + strconv.Quote(o.Dir) + `,"mcpServers":[]}`,
		`"method":"session/prompt","params":{"prompt":[{"text":"do it","type":"text"}],"sessionId":"s1"}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
	if strings.Contains(got, "session/cancel") {
		t.Fatal("cancelled a finished turn")
	}
}

func TestPermissions(t *testing.T) {
	cancelled := `"result":{"outcome":{"outcome":"cancelled"}}`
	for _, allow := range []bool{false, true} {
		o, log := options(t, "permission")
		o.Allow = allow
		result, err := Run(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(received(t, log), "\n")[3:]
		want := []string{cancelled, cancelled, cancelled, cancelled, `"error":{"code":-32601`}
		approved := 0
		if allow {
			// The narrower grant wins; reject-only and foreign requests stay refused.
			want[0], want[1] = `"optionId":"once","outcome":"selected"`, `"optionId":"always","outcome":"selected"`
			approved = 2
		}
		for i, v := range want {
			if !strings.Contains(lines[i], v) {
				t.Fatalf("allow=%t reply %d: %s", allow, i, lines[i])
			}
		}
		if result.Approved != approved || result.Refused != 4-approved {
			t.Fatal(result)
		}
	}
}

func TestFailures(t *testing.T) {
	for mode, want := range map[string]string{
		"exit":     "exited before answering",
		"version":  "protocol version",
		"auth":     "requires authentication (session/new)",
		"rpcerror": "code -32603): bad [31mxxx",
		"huge":     "over the size limit",
	} {
		t.Run(mode, func(t *testing.T) {
			o, _ := options(t, mode)
			o.MaxLine = 8192
			_, err := Run(context.Background(), o)
			if err == nil || !strings.Contains(err.Error(), want) || len(err.Error()) > 300 {
				t.Fatal(err)
			}
		})
	}
	o, _ := options(t, "refusal")
	if r, err := Run(context.Background(), o); err != nil || r.StopReason != "refusal" {
		t.Fatal(r, err)
	}
	for _, command := range [][]string{nil, {""}, {"/no/such/harness"}} {
		if _, err := Run(context.Background(), Options{Command: command}); !errors.Is(err, ErrStart) {
			t.Fatal(command, err)
		}
	}
}

func TestTimeoutsKillTheProcessGroup(t *testing.T) {
	o, log := options(t, "silent")
	o.SetupTimeout = 500 * time.Millisecond
	if _, err := Run(context.Background(), o); !errors.Is(err, ErrSetupTimeout) {
		t.Fatal(err)
	}
	gone(t, log)

	o, log = options(t, "hang")
	o.Timeout = time.Second
	var out bytes.Buffer
	o.Out = &out
	if _, err := Run(context.Background(), o); !errors.Is(err, ErrTimeout) {
		t.Fatal(err)
	}
	gone(t, log)
	if out.String() != "working" || !strings.Contains(received(t, log), `"method":"session/cancel","params":{"sessionId":"s1"}`) {
		t.Fatal(out.String(), received(t, log))
	}
}

func TestCancelAndLingeringAgent(t *testing.T) {
	o, log := options(t, "hang")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o.Out = writerFunc(func(p []byte) (int, error) { cancel(); return len(p), nil })
	if _, err := Run(ctx, o); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	gone(t, log)
	if !strings.Contains(received(t, log), "session/cancel") {
		t.Fatal("no cancel")
	}
	if _, err := Run(ctx, o); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	// An agent that finishes but ignores EOF and SIGTERM is killed, and the run
	// still succeeds.
	o, log = options(t, "linger")
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	gone(t, log)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestStalledOrBrokenOutput(t *testing.T) {
	read, write := io.Pipe()
	defer read.Close()
	o, _ := options(t, "flood")
	o.Out, o.Timeout = write, time.Second
	start := time.Now()
	if _, err := Run(context.Background(), o); !errors.Is(err, ErrTimeout) || time.Since(start) > 10*time.Second {
		t.Fatal(err)
	}
	// A reader slower than the grace period still gets everything.
	o, _ = options(t, "ok")
	var slow bytes.Buffer
	o.Out = writerFunc(func(p []byte) (int, error) { time.Sleep(3 * o.Grace); return slow.Write(p) })
	if _, err := Run(context.Background(), o); err != nil || slow.String() != "hello world\n" {
		t.Fatal(err, slow.String())
	}
	o, _ = options(t, "ok")
	o.Out = writerFunc(func([]byte) (int, error) { return 0, errors.New("closed") })
	if _, err := Run(context.Background(), o); err == nil || err.Error() != "cannot write output" {
		t.Fatal(err)
	}
}
