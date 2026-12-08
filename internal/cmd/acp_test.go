package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestACP(t *testing.T) {
	r := newHandoffRig(t, "", "")
	bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
	path := filepath.Join(bin, "claude")
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script = []byte(strings.Replace(string(script), `printf 'done by %s\n' "$SB_ACTIVE_ACCOUNT"`, `printf 'done '; /bin/sleep 0.05; printf 'by %s\n' "$SB_ACTIVE_ACCOUNT"`, 1))
	if err := os.WriteFile(path, script, 0o700); err != nil {
		t.Fatal(err)
	}
	input, send := io.Pipe()
	output, receive := io.Pipe()
	r.app.In = input
	r.app.Out = receive
	done := make(chan int, 1)
	go func() {
		done <- r.app.Run([]string{"--no-log", "--account", "claude/work", "acp"})
		_ = receive.Close()
	}()
	scan := bufio.NewScanner(output)
	read := func() map[string]any {
		t.Helper()
		if !scan.Scan() {
			t.Fatalf("missing response: %v", scan.Err())
		}
		var m map[string]any
		if json.Unmarshal(scan.Bytes(), &m) != nil || m["jsonrpc"] != "2.0" {
			t.Fatalf("invalid JSON-RPC: %s", scan.Text())
		}
		return m
	}
	write := func(line string) {
		t.Helper()
		if _, err := fmt.Fprintln(send, line); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":2,"clientCapabilities":{}}}`)
	if m := read(); m["result"].(map[string]any)["protocolVersion"] != float64(1) {
		t.Fatal(m)
	}
	write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"relative"}}`)
	if read()["error"].(map[string]any)["code"] != float64(-32602) {
		t.Fatal("bad cwd")
	}
	cwd, _ := os.Getwd()
	b, _ := json.Marshal(cwd)
	write(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":%s,"mcpServers":[]}}`, b))
	id := read()["result"].(map[string]any)["sessionId"].(string)
	for _, task := range []string{"first task", "second task"} {
		write(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":%q}]}}`, id, task))
		var text string
		for {
			m := read()
			if m["method"] == "session/update" {
				update := m["params"].(map[string]any)["update"].(map[string]any)
				text += update["content"].(map[string]any)["text"].(string)
				continue
			}
			if m["result"].(map[string]any)["stopReason"] != "end_turn" || text != "done by claude/work\n" {
				t.Fatalf("%v %q", m, text)
			}
			break
		}
	}
	if prompt := r.received("claude/work", "prompt"); !strings.Contains(prompt, "first task") || !strings.Contains(prompt, "done by claude/work") || !strings.Contains(prompt, "second task") {
		t.Fatal(prompt)
	}
	write(`{`)
	if read()["error"].(map[string]any)["code"] != float64(-32700) {
		t.Fatal("parse error")
	}
	write(`{"jsonrpc":"2.0","id":5,"method":"missing"}`)
	if read()["error"].(map[string]any)["code"] != float64(-32601) {
		t.Fatal("unknown method")
	}
	write(`{"jsonrpc":"2.0","id":6,"method":"session/prompt","params":{"sessionId":"missing","prompt":[{"type":"text","text":"x"}]}}`)
	if e := read()["error"].(map[string]any); e["code"] != float64(-32002) || e["message"] != "session not found" || e["data"].(map[string]any)["sessionId"] != "missing" {
		t.Fatalf("unknown session: %v", e)
	}
	write(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"missing"}}`)
	for _, params := range []string{`{}`, `{"sessionId":null}`, `{"sessionId":42}`, `[]`} {
		write(fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":%s}`, params))
		if e := read()["error"].(map[string]any); e["code"] != float64(-32602) || e["message"] != "invalid params" {
			t.Fatalf("invalid session ID %s: %v", params, e)
		}
	}
	_ = send.Close()
	if code := <-done; code != 0 {
		t.Fatal(code)
	}
}

func TestACPCancel(t *testing.T) {
	r := newHandoffRig(t, "", "")
	bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
	pidfile := filepath.Join(t.TempDir(), "pid")
	argvfile := filepath.Join(t.TempDir(), "argv")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$*\" > %q\ncase \"$*\" in *cancelled-task*) /bin/sleep 30 & child=$!; echo $child > %q; trap 'wait $child; exit 0' TERM; printf 'started\\n'; wait $child ;; *) printf 'finished\\n' ;; esac\n", argvfile, pidfile)
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	input, send := io.Pipe()
	output, receive := io.Pipe()
	r.app.In = input
	r.app.Out = receive
	done := make(chan int, 1)
	go func() {
		done <- r.app.Run([]string{"--no-log", "--account", "claude/work", "acp"})
		_ = receive.Close()
	}()
	scan := bufio.NewScanner(output)
	read := func() map[string]any {
		t.Helper()
		if !scan.Scan() {
			t.Fatal("missing message")
		}
		var m map[string]any
		if json.Unmarshal(scan.Bytes(), &m) != nil {
			t.Fatal(scan.Text())
		}
		return m
	}
	cwd, _ := os.Getwd()
	b, _ := json.Marshal(cwd)
	_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"session/new\",\"params\":{\"cwd\":%s}}\n", b)
	id := read()["result"].(map[string]any)["sessionId"].(string)
	_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"session/prompt\",\"params\":{\"sessionId\":%q,\"prompt\":[{\"type\":\"text\",\"text\":\"cancelled-task\"}]}}\n", id)
	if m := read(); m["method"] != "session/update" {
		t.Fatal(m)
	}
	start := time.Now()
	_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"method\":\"session/cancel\",\"params\":{\"sessionId\":%q}}\n", id)
	if m := read(); m["result"].(map[string]any)["stopReason"] != "cancelled" {
		t.Fatal(m)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatal("cancel was slow")
	}
	pidBytes, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// A killed child can briefly remain a zombie until its parent reaps it.
	if syscall.Kill(pid, 0) == nil {
		t.Fatal("grandchild survived cancellation")
	}
	_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"session/prompt\",\"params\":{\"sessionId\":%q,\"prompt\":[{\"type\":\"text\",\"text\":\"next task\"}]}}\n", id)
	if m := read(); m["method"] != "session/update" {
		t.Fatal(m)
	}
	if m := read(); m["result"].(map[string]any)["stopReason"] != "end_turn" {
		t.Fatal(m)
	}
	argv, err := os.ReadFile(argvfile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(argv), "cancelled-task") {
		t.Fatal("cancelled task replayed")
	}
	_ = send.Close()
	if code := <-done; code != 0 {
		t.Fatal(code)
	}
}

func TestACPFailedRoutingReportsReason(t *testing.T) {
	r := newHandoffRig(t, "", "")
	r.app.Probe = &fakeProbe{}
	input, send := io.Pipe()
	output, receive := io.Pipe()
	r.app.In, r.app.Out = input, receive
	done := make(chan int, 1)
	go func() { done <- r.app.Run([]string{"--no-log", "acp"}); _ = receive.Close() }()
	scan := bufio.NewScanner(output)
	read := func() map[string]any {
		t.Helper()
		if !scan.Scan() {
			t.Fatalf("missing JSON-RPC message: %v", scan.Err())
		}
		var m map[string]any
		if json.Unmarshal(scan.Bytes(), &m) != nil || m["jsonrpc"] != "2.0" {
			t.Fatalf("invalid JSON-RPC: %s", scan.Text())
		}
		return m
	}
	cwd, _ := os.Getwd()
	b, _ := json.Marshal(cwd)
	_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"session/new\",\"params\":{\"cwd\":%s}}\n", b)
	id := read()["result"].(map[string]any)["sessionId"].(string)
	_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"session/prompt\",\"params\":{\"sessionId\":%q,\"prompt\":[{\"type\":\"text\",\"text\":\"test\"}]}}\n", id)
	m := read()
	failure, ok := m["error"].(map[string]any)
	if !ok || failure["code"] != float64(-32603) {
		t.Fatal(m)
	}
	text := failure["message"].(string)
	if !strings.Contains(text, "routed run failed (exit 3)") || !strings.Contains(text, "no eligible signed-in account") {
		t.Fatal(text)
	}

	_ = send.Close()
	if code := <-done; code != 0 {
		t.Fatal(code)
	}
	if scan.Scan() {
		t.Fatalf("unexpected stdout: %s", scan.Text())
	}
	if !strings.Contains(r.diag.String(), "no eligible signed-in account") {
		t.Fatal(r.diag.String())
	}
}

func TestACPChildFailureReasons(t *testing.T) {
	for _, tc := range []struct {
		name, config, account, want string
		handoff                     bool
	}{
		{"exit", "", "codex/work", "codex/work exited 1; see sb's stderr log", false},
		{"handoff", "default = 'codex'", "", "claude/work exited 1; see sb's stderr log", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoffRig(t, tc.config, "")
			bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
			codex := "#!/bin/sh\necho private-cli-error >&2\nexit 1\n"
			if tc.handoff {
				codex = "#!/bin/sh\necho 'ERROR: You\u2019ve hit your usage limit. Try again in 2h.' >&2\nexit 1\n"
			}
			for name, script := range map[string]string{"codex": codex, "claude": "#!/bin/sh\necho private-cli-error >&2\nexit 1\n"} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			input, send := io.Pipe()
			output, receive := io.Pipe()
			r.app.In, r.app.Out = input, receive
			done := make(chan int, 1)
			go func() {
				args := []string{"--no-log"}
				if tc.account != "" {
					args = append(args, "--account", tc.account)
				}
				args = append(args, "acp")
				done <- r.app.Run(args)
				_ = receive.Close()
			}()
			scan := bufio.NewScanner(output)
			read := func() map[string]any {
				t.Helper()
				if !scan.Scan() {
					t.Fatal("missing response")
				}
				var m map[string]any
				if err := json.Unmarshal(scan.Bytes(), &m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			cwd, _ := os.Getwd()
			b, _ := json.Marshal(cwd)
			_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"session/new\",\"params\":{\"cwd\":%s}}\n", b)
			id := read()["result"].(map[string]any)["sessionId"].(string)
			_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"session/prompt\",\"params\":{\"sessionId\":%q,\"prompt\":[{\"type\":\"text\",\"text\":\"build a thing\"}]}}\n", id)
			m := read()
			failure, ok := m["error"].(map[string]any)
			if !ok || failure["code"] != float64(-32603) {
				t.Fatal(m)
			}
			msg := failure["message"].(string)
			if !strings.Contains(msg, tc.want) || strings.Contains(msg, "private-cli-error") || strings.Contains(msg, "cooldown until") {
				t.Fatal(msg)
			}
			_ = send.Close()
			if code := <-done; code != 0 {
				t.Fatal(code)
			}
		})
	}
}

func TestACPFailureHistoryAndHint(t *testing.T) {
	for _, stderr := range []string{"boom", "Not inside a trusted directory and --skip-git-repo-check was not specified."} {
		t.Run(stderr, func(t *testing.T) {
			r := newHandoffRig(t, "", "")
			bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
			record := filepath.Join(t.TempDir(), "args")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$*\" > %q\ncase \"$*\" in *fail-marker) echo %q >&2; echo failed-reply; exit 1;; esac\necho successful-reply\n", record, stderr)
			if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			in, send := io.Pipe()
			out, receive := io.Pipe()
			r.app.In, r.app.Out = in, receive
			done := make(chan int, 1)
			go func() { done <- r.app.Run([]string{"--no-log", "--account", "codex/work", "acp"}); _ = receive.Close() }()
			scan := bufio.NewScanner(out)
			read := func() map[string]any {
				t.Helper()
				if !scan.Scan() {
					t.Fatal("missing response")
				}
				var m map[string]any
				if err := json.Unmarshal(scan.Bytes(), &m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			cwd, _ := json.Marshal(t.TempDir())
			fmt.Fprintf(send, `{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s}}`+"\n", cwd)
			id := read()["result"].(map[string]any)["sessionId"].(string)
			for i, task := range []string{"first-prompt", "fail-marker", "third-prompt"} {
				fmt.Fprintf(send, `{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":%q}]}}`+"\n", i+2, id, task)
				for {
					m := read()
					if m["method"] != nil {
						continue
					}
					if i != 1 && m["result"] == nil {
						t.Fatal(m)
					}
					if i == 1 {
						msg := m["error"].(map[string]any)["message"].(string)
						if strings.Contains(msg, stderr) || (strings.Contains(msg, "Codex refuses") != (stderr != "boom")) {
							t.Fatal(msg)
						}
						if stderr == "boom" && !strings.Contains(msg, "; see sb's stderr log") {
							t.Fatal(msg)
						}
					}
					break
				}
			}
			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			if !strings.Contains(text, "first-prompt") || !strings.Contains(text, "successful-reply") || !strings.Contains(text, "fail-marker") || strings.Contains(text, "failed-reply") {
				t.Fatal(text)
			}
			_ = send.Close()
			if code := <-done; code != 0 {
				t.Fatal(code)
			}
		})
	}
}

func TestACPDisconnectAndSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{0, syscall.SIGTERM, syscall.SIGINT} {
		t.Run(fmt.Sprint(sig), func(t *testing.T) {
			r := newHandoffRig(t, "", "")
			bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
			childfile := filepath.Join(t.TempDir(), "child")
			grandfile := filepath.Join(t.TempDir(), "grand")
			script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\n/bin/sleep 30 & child=$!\necho $child > %q\ntrap 'wait $child; exit 0' TERM\necho started\nwait $child\n", childfile, grandfile)
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			in, send := io.Pipe()
			out, receive := io.Pipe()
			r.app.In, r.app.Out = in, receive
			r.app.acpSignals = make(chan os.Signal, 1)
			done := make(chan int, 1)
			go func() {
				done <- r.app.Run([]string{"--no-log", "--account", "claude/work", "acp"})
				_ = receive.Close()
			}()
			scan := bufio.NewScanner(out)
			read := func() map[string]any {
				t.Helper()
				if !scan.Scan() {
					t.Fatal("missing response")
				}
				var m map[string]any
				if err := json.Unmarshal(scan.Bytes(), &m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			cwd, _ := json.Marshal(t.TempDir())
			fmt.Fprintf(send, `{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s}}`+"\n", cwd)
			id := read()["result"].(map[string]any)["sessionId"].(string)
			fmt.Fprintf(send, `{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":"wait"}]}}`+"\n", id)
			read()
			fmt.Fprintf(send, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":"wait"}]}}`+"\n", id)
			if msg := read()["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "session busy") {
				t.Fatal(msg)
			}
			pids := []int{}
			for _, file := range []string{childfile, grandfile} {
				b, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
				if err != nil {
					t.Fatal(err)
				}
				pids = append(pids, pid)
			}
			if sig == 0 {
				_ = send.Close()
			} else {
				r.app.acpSignals <- sig
			}
			// Drain any cancellation response so the pipe cannot block shutdown.
			go io.Copy(io.Discard, out)
			select {
			case code := <-done:
				want := 0
				if sig != 0 {
					want = 128 + int(sig)
				}
				if code != want {
					t.Fatal(code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("shutdown timed out")
			}
			_ = send.Close()
			for _, pid := range pids {
				deadline := time.Now().Add(time.Second)
				for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if syscall.Kill(pid, 0) == nil {
					t.Fatalf("process %d survived", pid)
				}
			}
		})
	}
}

func TestACPLongLines(t *testing.T) {
	r := newHandoffRig(t, "", "")
	in, send := io.Pipe()
	out, receive := io.Pipe()
	r.app.In, r.app.Out = in, receive
	done := make(chan int, 1)
	go func() { done <- r.app.Run([]string{"--no-log", "acp"}); _ = receive.Close() }()
	scan := bufio.NewScanner(out)
	read := func() map[string]any {
		t.Helper()
		if !scan.Scan() {
			t.Fatal("missing response")
		}
		var m map[string]any
		if err := json.Unmarshal(scan.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	go func() {
		fmt.Fprintln(send, strings.Repeat("x", 2*1024*1024))
		fmt.Fprintln(send, strings.Repeat("x", 32*1024*1024+1))
		fmt.Fprintln(send, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
		_ = send.Close()
	}()
	if m := read(); m["error"].(map[string]any)["code"] != float64(-32700) {
		t.Fatal(m)
	}
	if m := read(); m["id"] != nil || m["error"].(map[string]any)["code"] != float64(-32600) {
		t.Fatal(m)
	}
	if m := read(); m["result"] == nil {
		t.Fatal(m)
	}
	if code := <-done; code != 0 {
		t.Fatal(code)
	}
}
