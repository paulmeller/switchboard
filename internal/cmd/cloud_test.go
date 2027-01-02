package cmd

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"switchboard/internal/cloud"
	"switchboard/internal/jobs"
)

// fakeGitHub serves one repository's replies branch and webhook endpoint.
type fakeGitHub struct {
	mu     sync.Mutex
	files  map[string]string // path to content; none means no branch
	rev    int
	calls  []string
	hooks  []string
	status int // for POST hooks
	// onRef, when set, runs before a ref request is answered.
	onRef func(*http.Request)
	// Git objects posted by clean. onPatch runs before a ref update is judged.
	deletes []string
	writes  map[string]string
	parents []string
	patches []string
	onPatch func()
}

func (f *fakeGitHub) set(path, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = content
	f.rev++
}

func (f *fakeGitHub) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/repos/o/r/")
	f.calls = append(f.calls, r.Method+" "+path)
	sha := func(n int) string { return fmt.Sprintf("%040x", n) }
	names := []string{}
	for name := range f.files {
		names = append(names, name)
	}
	slices.Sort(names)
	// As in git, a blob is named by its content.
	blob := func(name string) string { return fmt.Sprintf("%x", sha1.Sum([]byte(name+"\x00"+f.files[name]))) }
	switch {
	case path == "hooks" && r.Method == "POST":
		body, _ := io.ReadAll(r.Body)
		f.hooks = append(f.hooks, string(body))
		w.WriteHeader(f.status)
		if f.status == 422 {
			_, _ = w.Write([]byte(`{"errors":[{"message":"Hook already exists on this repository"}]}`))
		}
	case path == "git/ref/heads/replies":
		if f.onRef != nil {
			f.onRef(r)
		}
		if len(f.files) == 0 {
			w.WriteHeader(404)
			return
		}
		etag := fmt.Sprintf("\"v%d\"", f.rev)
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(304)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ref": "refs/heads/replies", "object": map[string]string{"sha": sha(f.rev)}})
	case strings.HasPrefix(path, "git/commits/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": sha(500000 + f.rev)}})
	case path == "git/trees" && r.Method == "POST":
		var in struct {
			Base string           `json:"base_tree"`
			Tree []map[string]any `json:"tree"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.deletes, f.writes = nil, map[string]string{}
		for _, e := range in.Tree {
			if in.Base != sha(500000+f.rev) {
				continue
			}
			if v, ok := e["sha"]; ok && v == nil {
				f.deletes = append(f.deletes, e["path"].(string))
			} else if text, ok := e["content"].(string); ok {
				f.writes[e["path"].(string)] = text
			}
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]string{"sha": sha(600000)})
	case path == "git/commits" && r.Method == "POST":
		var in struct {
			Parents []string `json:"parents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.parents = in.Parents
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]string{"sha": sha(700000)})
	case path == "git/refs/heads/replies" && r.Method == "PATCH":
		body, _ := io.ReadAll(r.Body)
		f.patches = append(f.patches, string(body))
		if f.onPatch != nil {
			f.onPatch()
		}
		// Only a fast-forward of the current tip is accepted.
		if !slices.Equal(f.parents, []string{sha(f.rev)}) {
			w.WriteHeader(422)
			return
		}
		for _, name := range f.deletes {
			delete(f.files, name)
		}
		maps.Copy(f.files, f.writes)
		f.rev++
	case strings.HasPrefix(path, "git/trees/"):
		tree := []map[string]any{}
		for _, name := range names {
			tree = append(tree, map[string]any{"path": name, "type": "blob", "sha": blob(name), "size": len(f.files[name])})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tree": tree})
	case strings.HasPrefix(path, "git/blobs/"):
		for _, name := range names {
			if strings.HasSuffix(path, blob(name)) {
				_ = json.NewEncoder(w).Encode(map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(f.files[name]))})
				return
			}
		}
		w.WriteHeader(404)
	default:
		w.WriteHeader(404)
	}
}

type cloudRig struct {
	t         *testing.T
	app       *App
	out, diag bytes.Buffer
	gh        *fakeGitHub
	home      string
	repo      string
	bin       string
}

const rigClaude = `#!/bin/sh
{ printf 'account=%s\n' "$SB_ACTIVE_ACCOUNT"; printf 'leak=%s%s\n' "$SB_WEBHOOK_SECRET" "$SB_CLOUD_WEBHOOK_SECRET"; printf '<%s>\n' "$@"; } >> "$HOME/calls"
pwd > "$HOME/pwd"
if [ "$1" = -p ]; then
  [ -f "$HOME/fail" ] && { echo private-failure >&2; exit 1; }
  [ -f "$HOME/refuse" ] && { echo '{"ok":false,"error":"private-failure"}'; exit 0; }
  [ -f "$HOME/garbled" ] && { echo private-failure; exit 0; }
  [ -f "$HOME/hang" ] && exec sleep 5
  [ -f "$HOME/killed" ] && kill -9 $$
  echo '{"ok":true,"session_id":"session_01","url":"https://claude.ai/code/session_01"}'
  exit 0
fi
if [ -f "$HOME/trust" ]; then
  printf 'Quick safety check\r\n❯ 1. Yes, I trust this folder\r\n  2. No, exit\r\n'
  read answer
fi
[ -f "$HOME/exit1" ] && exit 1
[ -f "$HOME/stuck" ] && exec sleep 5
[ -f "$HOME/unreported" ] && exit 0
if [ -f "$HOME/next" ]; then
  id=$(cat "$HOME/next")
else
  echo . >> "$HOME/created"
  id=session_0$(($(wc -l < "$HOME/created")))
fi
printf 'Created cloud session: Fix it\r\nView: https://claude.ai/code/%s\r\n' "$id"
`

func newCloudRig(t *testing.T) *cloudRig {
	t.Helper()
	r := &cloudRig{t: t, home: t.TempDir(), bin: t.TempDir(), gh: &fakeGitHub{files: map[string]string{}, status: 201}}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r.repo = repo
	r.write(filepath.Join(r.bin, "claude"), rigClaude)
	t.Setenv("PATH", r.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", r.home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	cfg := filepath.Join(r.home, "config.toml")
	r.write(cfg, "[classifier]\nprovider='off'\n[[tool_accounts]]\nid='claude/work'\ntoken_env='T1'\n[[tool_accounts]]\nid='claude/personal'\ntoken_env='T2'\n")
	r.git(r.repo, "init", "-q", "-b", "main")
	r.git(r.repo, "remote", "add", "origin", "git@github.com:o/r.git")
	server := httptest.NewServer(r.gh)
	t.Cleanup(server.Close)
	r.app = &App{Home: r.home, Out: &r.out, Err: &r.diag, GitHubURL: server.URL, Probe: &fakeProbe{signed: true}, UsageSource: headroomSource{}, Env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + r.home, "GIT_CONFIG_NOSYSTEM=1", "SB_CONFIG=" + cfg, "XDG_STATE_HOME=" + filepath.Join(r.home, "state"), "XDG_DATA_HOME=" + filepath.Join(r.home, "data"),
		"T1=fake-one", "T2=fake-two", "SB_WEBHOOK_SECRET=hidden", "SB_CLOUD_WEBHOOK_SECRET=hook-s3cr3t",
	}}
	return r
}

func (r *cloudRig) write(path, content string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		r.t.Fatal(err)
	}
}

func (r *cloudRig) read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func (r *cloudRig) git(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatal(args, string(out))
	}
	return strings.TrimSpace(string(out))
}

func (r *cloudRig) run(args ...string) int {
	r.out.Reset()
	r.diag.Reset()
	return r.app.Run(args)
}

func (r *cloudRig) want(code int, args ...string) map[string]any {
	r.t.Helper()
	if got := r.run(args...); got != code {
		r.t.Fatalf("%v: exit %d, want %d\n%s%s", args, got, code, r.diag.String(), r.out.String())
	}
	doc := map[string]any{}
	if r.out.Len() > 0 && slices.Contains(args, "--json") {
		if err := json.Unmarshal(r.out.Bytes(), &doc); err != nil {
			r.t.Fatal(err, r.out.String())
		}
	}
	return doc
}

func (r *cloudRig) only() cloud.Job {
	r.t.Helper()
	s, err := cloud.Load(r.app.cloudPath())
	if err != nil || len(s.Jobs) != 1 {
		r.t.Fatal("jobs", s.Jobs, err)
	}
	return s.Jobs[0]
}

func reply(token string, turn int, msg string) string {
	b, _ := json.Marshal(map[string]any{"job_token": token, "turn": turn, "session_id": "hook-1", "hook_event_name": "Stop", "timestamp": time.Unix(int64(1000+turn), 0).UTC().Format(time.RFC3339), "message": msg})
	return string(b) + "\n"
}

func TestCloudClaude(t *testing.T) {
	r := newCloudRig(t)
	sub := filepath.Join(r.repo, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(r.home, "calls")
	for _, args := range [][]string{
		{"cloud", "claude"},
		{"cloud", "claude", "--prompt", "a", "--prompt-file", "-"},
		{"cloud", "claude", "--prompt", " "},
		{"cloud", "claude", "--prompt", strings.Repeat("x", 101<<10)},
		{"cloud", "claude", "--prompt", "a", "--repo", "o/other"},
		{"cloud", "claude", "--prompt", "a", "--repo", "bad"},
		{"cloud", "claude", "--prompt", "a", "--cwd", r.home},
		{"cloud", "claude", "--prompt", "a", "--cwd", filepath.Join(r.repo, "missing")},
		{"cloud", "claude", "nobody", "--prompt", "a"},
		{"cloud", "claude", "work", "--account", "claude/personal", "--prompt", "a"},
		{"cloud", "claude", "--prompt", "a", "--wait", "--poll-interval", "1ms"},
		{"--tag", "x", "cloud", "claude", "--prompt", "a"},
		{"--stop-at", "50", "cloud", "poll"},
		{"cloud"},
	} {
		r.want(2, args...)
	}
	r.want(3, "--stop-at", "1", "cloud", "claude", "--cwd", r.repo, "--prompt", "a")

	dry := r.want(0, "--json", "--dry-run", "cloud", "claude", "work", "--cwd", sub, "--repo", "O/R", "--prompt", "private task")
	if dry["account"] != "claude/work" || dry["repo"] != "O/R" || dry["cwd"] != sub || strings.Contains(r.out.String(), "private task") || !strings.HasPrefix(dry["job_token"].(string), "sbcloud-") {
		t.Fatal(r.out.String())
	}
	if command := dry["command"].([]any); command[1] != "--name" || command[2] != "sb: O/R 1" || dry["session"] != "new" {
		t.Fatal(command)
	}
	if r.read(calls) != "" {
		t.Fatal("dry run launched claude")
	}
	if _, err := os.Stat(r.app.cloudPath()); !os.IsNotExist(err) {
		t.Fatal("dry run wrote state")
	}

	r.write(filepath.Join(r.home, "trust"), "")
	r.want(1, "cloud", "claude", "--cwd", r.repo, "--prompt", "a")
	if !strings.Contains(r.diag.String(), "--trust") {
		t.Fatal(r.diag.String())
	}
	r.want(1, "cloud", "claude", "--cwd", sub, "--trust", "--prompt", "a")
	if s, _ := cloud.Load(r.app.cloudPath()); len(s.Jobs) != 0 {
		t.Fatal("failed launch recorded")
	}
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}

	r.app.In = strings.NewReader("do it")
	got := r.want(0, "--json", "cloud", "claude", "personal", "--cwd", r.repo, "--trust", "--prompt-file", "-")
	job := r.only()
	if got["session_id"] != "session_01" || got["session_url"] != "https://claude.ai/code/session_01" || got["state"] != "running" || job.Account != "claude/personal" || job.Title != "Fix it" || job.Turn != 1 || job.NextTurn != 2 || job.Repo != "o/r" {
		t.Fatal(r.out.String())
	}
	want := "account=claude/personal\nleak=\n<--name>\n<sb: o/r 1>\n<--cloud>\n<do it\n\n[sb-cloud-job:" + job.Token + " turn:1]>\n"
	if r.read(calls) != want || strings.TrimSpace(r.read(filepath.Join(r.home, "pwd"))) != r.repo {
		t.Fatalf("argv %q", r.read(calls))
	}
	if strings.Contains(r.read(r.app.cloudPath()), "do it") {
		t.Fatal("prompt stored")
	}
	// A prompt starting with a dash is still one argument, after the name.
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--trust", "--new-session", "--prompt=-v flag\nmore")
	if got := r.read(calls); !strings.Contains(got, "<--name>\n<sb: o/r 1>\n<--cloud=-v flag\nmore\n\n[sb-cloud-job:") {
		t.Fatalf("argv %q", got)
	}
}

func TestCloudSendAndWait(t *testing.T) {
	r := newCloudRig(t)
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "one")
	job := r.only()
	calls := filepath.Join(r.home, "calls")
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	r.want(2, "cloud", "send", "nope", "--prompt", "x")
	r.want(2, "cloud", "send", job.ID)
	r.want(3, "--stop-at", "1", "cloud", "send", job.ID, "--prompt", "x")
	dry := r.want(0, "--json", "--dry-run", "cloud", "send", job.Token, "--prompt", "private")
	if dry["turn"] != 2.0 || r.only().NextTurn != 2 || r.read(calls) != "" || strings.Contains(r.out.String(), "private") {
		t.Fatal(r.out.String())
	}

	// A failed send burns its turn number but leaves the job as it was.
	fail := filepath.Join(r.home, "fail")
	r.write(fail, "")
	r.want(1, "cloud", "send", job.ID, "--prompt", "two")
	if strings.Contains(r.diag.String(), "private-failure") || r.only().Turn != 1 || r.only().NextTurn != 3 {
		t.Fatal(r.diag.String())
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}

	r.gh.set("replies/hook-1.jsonl", reply(job.Token, 1, "first")+reply(job.Token, 3, "third\x1b[31m\nline"))
	got := r.want(0, "--json", "--account", "claude/personal", "cloud", "send", "session_01", "--prompt=--three", "--wait")
	if got["turn"] != 3.0 || got["state"] != "ok" {
		t.Fatal(r.out.String())
	}
	want := "account=claude/personal\nleak=\n<-p>\n<--cloud>\n<session_01>\n<--output-format>\n<json>\n<-->\n<--three\n\n[sb-cloud-job:" + job.Token + " turn:3]>\n"
	if r.read(calls) != want {
		t.Fatalf("argv %q", r.read(calls))
	}
	r.want(0, "cloud", "poll")
	if strings.Contains(r.out.String(), "\x1b") || strings.Count(r.out.String(), "\n") != 1 {
		t.Fatalf("unsafe plain output %q", r.out.String())
	}

	// An unanswered --wait fails but keeps the job.
	clock := 0
	r.app.cloudSleep = func(context.Context, time.Duration) bool { clock++; return clock < 3 }
	r.want(1, "--json", "cloud", "send", job.ID, "--prompt", "four", "--wait")
	if r.only().State != "running" || !strings.Contains(r.diag.String(), "no reply yet") {
		t.Fatal(r.diag.String())
	}
}

func TestCloudPoll(t *testing.T) {
	r := newCloudRig(t)
	empty := r.want(0, "--json", "cloud", "poll")
	if len(empty["jobs"].([]any)) != 0 || len(r.gh.take()) != 0 {
		t.Fatal(r.out.String())
	}
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "one")
	job := r.only()
	for _, args := range [][]string{
		{"cloud", "poll", "--repo", "bad"},
		{"cloud", "poll", "--job", "nope"},
		{"cloud", "poll", "--job", job.ID, "--repo", "o/x"},
		{"cloud", "poll", "--watch", "--interval", "1ms"},
		{"--dry-run", "cloud", "poll"},
	} {
		r.want(2, args...)
	}
	status := func(doc map[string]any) string {
		return doc["repos"].([]any)[0].(map[string]any)["status"].(string)
	}
	if got := status(r.want(0, "--json", "cloud", "poll")); got != "no_branch" {
		t.Fatal(got)
	}
	r.gh.take()

	r.gh.set("replies/hook-1.jsonl", reply(job.Token, 1, "answer")+reply(job.Token, 1, "answer")+"not json\n")
	r.gh.set("README.md", "ignored")
	r.gh.set("replies/nested/x.jsonl", reply(job.Token, 1, "ignored"))
	r.gh.set("replies/note.txt", "ignored")
	doc := r.want(0, "--json", "cloud", "poll", "--job", job.Token)
	got := r.only()
	if status(doc) != "updated" || got.State != "ok" || got.Summary != "turn 1 replied" || len(got.Replies) != 1 || got.Replies[0].Message != "answer" || got.HookSessionID != "hook-1" {
		t.Fatal(r.out.String())
	}
	calls := r.gh.take()
	if len(calls) != 3 || calls[0] != "GET git/ref/heads/replies" || !strings.HasPrefix(calls[1], "GET git/trees/") || !strings.HasPrefix(calls[2], "GET git/blobs/") {
		t.Fatal(calls)
	}
	if got := status(r.want(0, "--json", "cloud", "poll")); got != "not_modified" || len(r.gh.take()) != 1 {
		t.Fatal(got)
	}
	// An unchanged file is not fetched again when the branch moves.
	r.gh.set("replies/other.jsonl", reply("sbcloud-0000000000000000", 1, "not ours"))
	r.want(0, "cloud", "poll")
	if calls = r.gh.take(); len(calls) != 3 || len(r.only().Replies) != 1 {
		t.Fatal(calls)
	}

	// --watch backs off while idle, resets on new replies and stops when --job is answered.
	if err := cloud.Update(r.app.cloudPath(), func(s *cloud.Store) error {
		s.Jobs[0].Turn, s.Jobs[0].NextTurn = 2, 4
		s.Jobs[0].Refresh()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var waits []time.Duration
	r.app.cloudSleep = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		switch len(waits) {
		case 3:
			r.gh.set("replies/hook-1.jsonl", reply(job.Token, 1, "answer")+reply("", 1, "linked"))
		case 5:
			r.gh.set("replies/hook-1.jsonl", reply(job.Token, 2, "second"))
		}
		return len(waits) < 20
	}
	r.want(0, "--json", "cloud", "poll", "--job", job.ID, "--watch", "--interval", "2s", "--max-backoff", "7s")
	want := []time.Duration{4 * time.Second, 7 * time.Second, 7 * time.Second, 2 * time.Second, 4 * time.Second}
	if !slices.Equal(waits, want) || r.only().State != "ok" {
		t.Fatal(waits, r.out.String())
	}
	waits = nil
	r.app.cloudSleep = func(context.Context, time.Duration) bool { return false }
	if err := cloud.Update(r.app.cloudPath(), func(s *cloud.Store) error { s.Jobs[0].Turn = 3; return nil }); err != nil {
		t.Fatal(err)
	}
	r.want(1, "cloud", "poll", "--job", job.ID, "--watch")
	r.want(0, "cloud", "poll", "--watch")
}

// A poll cut short before one whole round has not seen "not_modified".
func TestCloudPollCutShort(t *testing.T) {
	r := newCloudRig(t)
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "one")
	job := r.only()
	r.gh.set("replies/hook-1.jsonl", reply(job.Token, 1, "answer"))
	r.want(0, "cloud", "poll")
	status := func(doc map[string]any) string {
		return doc["repos"].([]any)[0].(map[string]any)["status"].(string)
	}
	if got := status(r.want(0, "--json", "cloud", "poll")); got != "not_modified" {
		t.Fatal(got)
	}
	// Timed out, under --watch with and without a job that is already answered.
	for _, extra := range [][]string{{}, {"--job", job.ID}} {
		args := append([]string{"--json", "cloud", "poll", "--watch", "--timeout", "1ns"}, extra...)
		if got := status(r.want(1, args...)); got != "incomplete" || !strings.Contains(r.diag.String(), "cut short") {
			t.Fatal(got, r.diag.String())
		}
	}
	// Interrupted single poll.
	r.gh.onRef = func(req *http.Request) {
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		select {
		case <-req.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}
	if got := status(r.want(1, "--json", "cloud", "poll")); got != "incomplete" || !strings.Contains(r.diag.String(), "cut short") {
		t.Fatal(got, r.diag.String())
	}
}

// githubFunc answers polls without a server.
type githubFunc func(ctx context.Context, path string) (cloud.Response, error)

func (f githubFunc) Do(ctx context.Context, _, path, _ string, _ []byte) (cloud.Response, error) {
	return f(ctx, path)
}

func TestWatchRepliesCutShort(t *testing.T) {
	r := newCloudRig(t)
	repos := []string{"o/a", "o/b", "o/c"}
	never := func(cloud.Store) bool { return false }
	r.app.cloudSleep = func(context.Context, time.Duration) bool { return true }
	// The context ends on the request numbered cut; o/a fails with HTTP 500
	// when broken.
	watch := func(cut int, broken bool) ([]cloud.Result, error) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		gh := githubFunc(func(_ context.Context, path string) (cloud.Response, error) {
			if calls++; calls == cut {
				cancel()
				return cloud.Response{}, context.Canceled
			}
			if broken && strings.Contains(path, "/o/a/") {
				return cloud.Response{Status: 500}, nil
			}
			return cloud.Response{Status: 304}, nil
		})
		return r.app.watchReplies(ctx, gh, repos, time.Second, time.Second, never)
	}
	statuses := func(results []cloud.Result) (out []string) {
		for _, result := range results {
			out = append(out, result.Status)
		}
		return out
	}
	results, err := watch(2, false)
	if err == nil || !slices.Equal(statuses(results), []string{"not_modified", "incomplete", "incomplete"}) {
		t.Fatal(statuses(results), err)
	}
	// An error already seen in the round is kept.
	if _, err := watch(2, true); err == nil || !strings.Contains(err.Error(), "o/a: ") {
		t.Fatal(err)
	}
	// After a whole round, running out of time is not a failure.
	if results, err := watch(5, false); err != nil || results[1].Status != "not_modified" {
		t.Fatal(statuses(results), err)
	}
	// But errors from that round, or the one cut short, still are.
	for _, cut := range []int{4, 5} {
		if _, err := watch(cut, true); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatal(cut, err)
		}
	}
}

func TestCloudPollReportsSkipped(t *testing.T) {
	r := newCloudRig(t)
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "one")
	job := r.only()
	r.gh.set("replies/big\x1b.jsonl", strings.Repeat("x", 5<<20+1))
	r.gh.set("replies/hook-1.jsonl", reply(job.Token, 1, "answer"))
	doc := r.want(0, "--json", "cloud", "poll")
	skipped := doc["repos"].([]any)[0].(map[string]any)["skipped"].([]any)
	if len(skipped) != 1 || skipped[0].(map[string]any)["size"] != float64(5<<20+1) || r.only().State != "ok" {
		t.Fatal(r.out.String())
	}
	// Still reported in plain output, safely, once the branch is unchanged.
	r.want(0, "cloud", "poll")
	if !strings.Contains(r.diag.String(), "skipped oversized reply file replies/big .jsonl") || strings.Contains(r.diag.String(), "\x1b") {
		t.Fatalf("%q", r.diag.String())
	}
}

func TestCloudJobsAndSchema(t *testing.T) {
	r := newCloudRig(t)
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "one")
	job := r.only()
	r.gh.set("replies/hook-1.jsonl", reply(job.Token, 1, "answer"))
	r.want(0, "cloud", "poll")
	r.gh.take()
	local := jobs.Start("dir", "exec")
	local.UpdatedAt = time.Unix(1, 0).UTC()
	if err := jobs.Save(r.app.jobsPath(), local); err != nil {
		t.Fatal(err)
	}
	list := func(args ...string) []jobs.Record {
		t.Helper()
		r.want(0, append([]string{"--json", "jobs"}, args...)...)
		var f jobs.File
		if err := json.Unmarshal(r.out.Bytes(), &f); err != nil {
			t.Fatal(err)
		}
		return f.Jobs
	}
	all := list()
	if len(all) != 2 || all[0].ID != job.ID || all[0].State != "ok" || all[0].SessionURL != job.SessionURL || all[0].SessionID != "session_01" || len(all[0].Replies) != 1 || all[0].ExitCode != nil || all[1].ID != local.ID {
		t.Fatal(r.out.String())
	}
	for _, args := range [][]string{{"--repo", "o/r"}, {"--state", "ok"}, {"--limit", "1"}, {"--updated-since", "2020-01-01T00:00:00Z"}} {
		if got := list(args...); len(got) != 1 || got[0].ID != job.ID {
			t.Fatal(args, r.out.String())
		}
	}
	list("--repo", "dir")
	if strings.Contains(r.out.String(), "session_") || strings.Contains(r.out.String(), "replies") {
		t.Fatal("local jobs gained cloud fields", r.out.String())
	}
	if len(r.gh.take()) != 0 {
		t.Fatal("sb jobs contacted GitHub")
	}
	schema := r.want(0, "--json", "schema")
	if schema["cloud_contract"] == nil {
		t.Fatal("no cloud contract")
	}
	for _, v := range []string{`"name":"cloud"`, `"name":"setup"`, `"name":"send"`, `"name":"poll"`, `"name":"trust"`} {
		if !strings.Contains(r.out.String(), v) {
			t.Error("schema lacks", v)
		}
	}
}

func TestCloudSetup(t *testing.T) {
	r := newCloudRig(t)
	bare := filepath.Join(t.TempDir(), "origin.git")
	r.git(r.home, "init", "-q", "--bare", "-b", "main", bare)
	r.git(r.repo, "remote", "set-url", "origin", bare)
	r.git(r.repo, "config", "user.name", "t")
	r.git(r.repo, "config", "user.email", "t@example.invalid")
	settings := filepath.Join(r.repo, cloud.SettingsPath)
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	r.write(settings, `{"model":"keep"}`)
	r.git(r.repo, "add", ".")
	r.git(r.repo, "commit", "-qm", "init")
	r.git(r.repo, "push", "-q", "origin", "main")
	head := r.git(r.repo, "rev-parse", "HEAD")
	setup := func(extra ...string) []string {
		return append([]string{"--json", "cloud", "setup", "--cwd", r.repo, "--repo", "o/r"}, extra...)
	}

	r.want(2, "cloud", "setup", "--cwd", r.repo) // origin is not GitHub
	r.want(2, setup("--webhook-url", "https://u:p@example.invalid/h")...)
	r.want(2, setup("--webhook-url", "https://example.invalid/h", "--webhook-secret-env", "UNSET")...)
	r.want(2, setup("--webhook-secret-env", "UNSET")...)
	r.want(2, setup("--branch", "replies")...)
	r.write(settings, `{"model":"uncommitted"}`)
	r.want(2, setup()...)
	r.git(r.repo, "checkout", "-q", "--", cloud.SettingsPath)

	// A pull request branch is built without touching the checkout.
	r.write(filepath.Join(r.bin, "gh"), "#!/bin/sh\necho \"$@\" >> \"$HOME/gh\"\necho https://github.com/o/r/pull/1\n")
	dry := r.want(0, append([]string{"--dry-run"}, setup("--pr", "--webhook-url", "https://example.invalid/h?key=q")...)...)
	if dry["branch"] != "chore/sb-cloud-hooks" || dry["pr"] != true || strings.Contains(r.out.String(), "key=q") || strings.Contains(r.out.String(), "s3cr3t") {
		t.Fatal(r.out.String())
	}
	if r.git(r.repo, "status", "--porcelain") != "" || r.git(r.repo, "branch", "--list", "chore/*") != "" || len(r.gh.take()) != 0 || r.read(filepath.Join(r.home, "gh")) != "" {
		t.Fatal("dry run had effects")
	}
	for range 2 {
		doc := r.want(0, setup("--pr")...)
		if doc["pull_request"] != "https://github.com/o/r/pull/1" {
			t.Fatal(r.out.String())
		}
	}
	if r.git(r.repo, "rev-parse", "HEAD") != head || r.git(r.repo, "status", "--porcelain") != "" || r.git(r.repo, "symbolic-ref", "--short", "HEAD") != "main" || strings.Count(r.git(r.repo, "worktree", "list"), "\n") != 0 {
		t.Fatal("checkout changed")
	}
	if r.git(bare, "rev-list", "--count", "main..chore/sb-cloud-hooks") != "1" || !strings.Contains(r.read(filepath.Join(r.home, "gh")), "pr create --repo o/r --base main --head chore/sb-cloud-hooks") {
		t.Fatal("pull request")
	}

	// On the current branch, with a webhook; staged work stays staged.
	r.write(filepath.Join(r.repo, "staged"), "x")
	r.git(r.repo, "add", "staged")
	doc := r.want(0, setup("--webhook-url", "https://example.invalid/h")...)
	if doc["webhook"] != "created" || len(r.gh.hooks) != 1 || !strings.Contains(r.gh.hooks[0], `"secret":"hook-s3cr3t"`) || !strings.Contains(r.gh.hooks[0], `"events":["push"]`) || !strings.Contains(r.gh.hooks[0], `"content_type":"json"`) {
		t.Fatal(r.out.String(), r.gh.hooks)
	}
	if strings.Contains(r.out.String()+r.diag.String(), "s3cr3t") {
		t.Fatal("secret printed")
	}
	if r.git(r.repo, "status", "--porcelain") != "A  staged" || r.git(bare, "rev-parse", "main") != r.git(r.repo, "rev-parse", "HEAD") {
		t.Fatal(r.git(r.repo, "status", "--porcelain"))
	}
	files := r.git(bare, "ls-tree", "-r", "main")
	if !strings.Contains(files, "100755") || !strings.Contains(files, cloud.HookPath) || strings.Contains(files, "staged") {
		t.Fatal(files)
	}
	if got := r.read(settings); !strings.Contains(got, `"model": "keep"`) || strings.Count(got, "sb-cloud-reply.sh") != 3 {
		t.Fatal(got)
	}
	// Re-running commits nothing and keeps the existing webhook.
	head = r.git(r.repo, "rev-parse", "HEAD")
	r.gh.status = 422
	if doc := r.want(0, setup("--webhook-url", "https://example.invalid/h")...); doc["webhook"] != "exists" || r.git(r.repo, "rev-parse", "HEAD") != head {
		t.Fatal(r.out.String())
	}
	r.gh.status = 403
	r.want(1, setup("--webhook-url", "https://example.invalid/h")...)
}
