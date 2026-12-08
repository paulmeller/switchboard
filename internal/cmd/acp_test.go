package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if read()["error"].(map[string]any)["code"] != float64(-32602) {
		t.Fatal("unknown session")
	}
	_ = send.Close()
	if code := <-done; code != 0 {
		t.Fatal(code)
	}
}

func TestACPCancel(t *testing.T) {
	r := newHandoffRig(t, "", "")
	bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
	script := "#!/bin/sh\nprintf 'started\\n'\nexec /bin/sleep 10\n"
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
	_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"session/prompt\",\"params\":{\"sessionId\":%q,\"prompt\":[{\"type\":\"text\",\"text\":\"test\"}]}}\n", id)
	if m := read(); m["method"] != "session/update" {
		t.Fatal(m)
	}
	_, _ = fmt.Fprintf(send, "{\"jsonrpc\":\"2.0\",\"method\":\"session/cancel\",\"params\":{\"sessionId\":%q}}\n", id)
	if m := read(); m["result"].(map[string]any)["stopReason"] != "cancelled" {
		t.Fatal(m)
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
	if m["method"] != "session/update" {
		t.Fatal(m)
	}
	update := m["params"].(map[string]any)["update"].(map[string]any)
	text := update["content"].(map[string]any)["text"].(string)
	if !strings.Contains(text, "routed run failed (exit 3)") || !strings.Contains(text, "no eligible signed-in account") {
		t.Fatal(text)
	}
	if m = read(); m["result"].(map[string]any)["stopReason"] != "end_turn" {
		t.Fatal(m)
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
