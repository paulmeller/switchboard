package cmd

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"switchboard/internal/jobs"
	"switchboard/internal/webhook"
)

type callback struct {
	jobs.Record
	Event string
	Kind  string
}

func receiver(t *testing.T, key string) (string, chan callback) {
	t.Helper()
	ch := make(chan callback, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var got callback
		if err != nil || json.Unmarshal(body, &got) != nil || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Switchboard-Event") != got.Event || !webhook.VerifySignature(key, body, r.Header.Get("X-Switchboard-Signature-256")) {
			t.Error("invalid signed callback")
		}
		if _, err := strconv.ParseInt(r.Header.Get("X-Switchboard-Timestamp"), 10, 64); err != nil {
			t.Error("timestamp")
		}
		if bytes.Contains(body, []byte(key)) || bytes.Contains(body, []byte("private task")) {
			t.Error("sensitive payload")
		}
		ch <- got
		w.WriteHeader(204)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, ch
}

func checkCallback(t *testing.T, ch chan callback, kind, state string, code int) {
	t.Helper()
	select {
	case got := <-ch:
		event := map[string]string{"ok": "job.finished", "failed": "job.failed", "needs_input": "job.needs_input"}[state]
		if got.Kind != kind || got.Event != event || got.State != state || got.ExitCode == nil || *got.ExitCode != code || got.ID == "" || got.Repo == "" || got.Job == "" || got.UpdatedAt.IsZero() || got.Summary == "" {
			t.Error("unexpected callback fields")
		}
	default:
		t.Fatal("missing callback")
	}
}

func TestExecJobCallbacks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", home)
	key := rand.Text()
	url, ch := receiver(t, key)
	path := filepath.Join(home, "jobs.json")
	var out, diag bytes.Buffer
	a := App{Home: home, Out: &out, Err: &diag, Env: []string{"PATH=" + home, "SB_JOBS_STATE=" + path, "SIGN_KEY=" + key}, Probe: profileProbe{map[string]bool{"codex/work": true}}, UsageSource: headroomSource{}}
	for _, tc := range []struct {
		kind, state, msg string
		code             int
	}{
		{"exec", "ok", "done", 0}, {"exec", "failed", "build failed", 7}, {"exec", "needs_input", "approval required", 1}, {"headless", "needs_input", "please sign in", 2},
	} {
		script := fmt.Sprintf("#!/bin/sh\n[ -z \"$SIGN_KEY\" ] || exit 99\necho '%s' >&2\nexit %d\n", tc.msg, tc.code)
		if err := os.WriteFile(filepath.Join(home, "codex"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		args := []string{"--no-log", "--account=codex/work", tc.kind, "--webhook-url", url, "--webhook-secret-env=SIGN_KEY"}
		if tc.kind == "headless" {
			args = append(args, "codex", "--prompt-file=-")
			a.In = strings.NewReader("private task")
		} else {
			args = append(args, "private task")
		}
		if got := a.Run(args); got != tc.code {
			t.Fatalf("%s exit %d", tc.kind, got)
		}
		checkCallback(t, ch, tc.kind, tc.state, tc.code)
	}
	b, err := os.ReadFile(path)
	if err != nil || bytes.Contains(b, []byte(key)) || bytes.Contains(b, []byte("private task")) || strings.Contains(diag.String(), key) {
		t.Fatal("unsafe or missing state")
	}
	if a.Run([]string{"--dry-run", "--no-log", "--account=codex/work", "exec", "--webhook-url", url, "private task"}) != 0 || len(ch) != 0 {
		t.Fatal("dry run")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(b, after) {
		t.Fatal("dry run changed state")
	}
}

func TestRexJobCallbacks(t *testing.T) {
	key := rand.Text()
	url, ch := receiver(t, key)
	for _, detach := range []bool{false, true} {
		for _, tc := range []struct {
			cmd, state string
			code       int
		}{{"true", "ok", 0}, {"exit 7", "failed", 7}, {"echo 'input required'; exit 1", "needs_input", 1}} {
			e := newRexEnv(t)
			e.extra = []string{"SB_WEBHOOK_URL=" + url, "SB_WEBHOOK_SECRET=" + key}
			args := []string{"rex", "run", "--repo=r", "--job=test", "--cwd", e.home}
			want := tc.code
			if detach {
				args = append(args, "--detach")
				want = 0
			}
			if code, _, diag := e.run(append(args, "--", tc.cmd)...); code != want || strings.Contains(diag, key) {
				t.Fatalf("run exit %d", code)
			}
			if detach {
				if code, _, _ := e.run("--dry-run", "rex", "reap"); code != 0 || len(ch) != 0 {
					t.Fatal("early notification")
				}
				if code, _, _ := e.run("rex", "reap"); code != 0 {
					t.Fatal("reap")
				}
			}
			checkCallback(t, ch, "rex", tc.state, tc.code)
			if code, _, _ := e.run("rex", "reap"); code != 0 || len(ch) != 0 {
				t.Fatal("repeat reap")
			}
			b, err := os.ReadFile(e.state)
			if err != nil || bytes.Contains(b, []byte(key)) || bytes.Contains(b, []byte(url)) {
				t.Fatal("unsafe rex state")
			}
		}
	}
}

func TestJobsCLIAndMCP(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "jobs.json")
	var out, diag bytes.Buffer
	a := App{Home: home, Out: &out, Err: &diag, Env: []string{"SB_JOBS_STATE=" + path}}
	if a.Run([]string{"jobs", "--json"}) != 0 || strings.TrimSpace(out.String()) != `{"jobs":[]}` {
		t.Fatal(out.String(), diag.String())
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("read created state")
	}
	if a.Run([]string{"jobs", "--updated-since=bad"}) != 2 || a.Run([]string{"jobs", "--updated-since=2026-01-01T00:00:00+24:00"}) != 2 || a.Run([]string{"jobs", "--limit=0"}) != 2 {
		t.Fatal("invalid filters accepted")
	}
	stamp := "2026-01-01T00:00:00Z"
	old := jobs.Start("repo", "old")
	old.UpdatedAt, _ = time.Parse(time.RFC3339, stamp)
	recent := jobs.Start("repo", "new")
	recent.UpdatedAt = old.UpdatedAt.Add(time.Second)
	if jobs.Save(path, old) != nil || jobs.Save(path, recent) != nil {
		t.Fatal("seed")
	}
	check := func(raw string) {
		t.Helper()
		var doc struct{ Jobs []map[string]any }
		if json.Unmarshal([]byte(raw), &doc) != nil || len(doc.Jobs) != 1 || doc.Jobs[0]["id"] != recent.ID {
			t.Fatal(raw)
		}
		for _, k := range strings.Fields("id repo job state updated_at exit_code summary") {
			if _, ok := doc.Jobs[0][k]; !ok {
				t.Error(k)
			}
		}
	}
	out.Reset()
	if a.Run([]string{"jobs", "--json", "--updated-since", stamp}) != 0 {
		t.Fatal(diag.String())
	}
	check(out.String())
	out.Reset()
	a.In = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sb_jobs","arguments":{"updated_since":"2026-01-01T00:00:00Z","repo":"repo","state":"running","limit":2}}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sb_jobs","arguments":{"updated_since":"bad"}}}
`)
	if a.Run([]string{"mcp"}) != 0 {
		t.Fatal(diag.String())
	}
	dec := json.NewDecoder(&out)
	var list struct {
		Result struct {
			Tools []struct {
				Name        string
				Annotations map[string]bool
			}
		}
	}
	var call struct {
		Result struct{ Content []struct{ Text string } }
	}
	var invalid struct{ Error struct{ Code int } }
	if dec.Decode(&list) != nil || dec.Decode(&call) != nil || dec.Decode(&invalid) != nil || invalid.Error.Code != -32602 || len(call.Result.Content) != 1 {
		t.Fatal("MCP response")
	}
	check(call.Result.Content[0].Text)
	for _, tool := range list.Result.Tools {
		if tool.Name == "sb_jobs" && reflect.DeepEqual(tool.Annotations, map[string]bool{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}) {
			return
		}
	}
	t.Fatal("missing annotations")
}

func TestJobsRexSnapshot(t *testing.T) {
	e := newRexEnv(t)
	if code, _, _ := e.run("rex", "run", "--repo=r", "--job=build", "--detach", "--", "true"); code != 0 {
		t.Fatal("detach")
	}
	calls := e.read("calls")
	code, out, _ := e.run("jobs", "--json", "--repo=r")
	var f jobs.File
	if code != 0 || json.Unmarshal([]byte(out), &f) != nil || len(f.Jobs) != 1 || f.Jobs[0].State != "running" || f.Jobs[0].ExitCode != nil || calls != e.read("calls") {
		t.Fatal("poll must only read state")
	}
	key := rand.Text()
	url, ch := receiver(t, key)
	e.extra = []string{"SB_WEBHOOK_SECRET=" + key, "SB_WEBHOOK_URL=" + url}
	if code, _, _ := e.run("rex", "run", "--repo=r", "--job=next", "--detach", "--", "true"); code != 0 {
		t.Fatal("run")
	}
	checkCallback(t, ch, "rex", "ok", 0)
}
