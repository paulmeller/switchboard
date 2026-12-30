package cloud

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"switchboard/internal/jobs"
)

func TestRemotesAndTokens(t *testing.T) {
	for _, url := range []string{"https://github.com/o-x/a.b.git", "https://user@github.com/o-x/a.b", "git@github.com:o-x/a.b.git", "ssh://git@github.com/o-x/a.b/"} {
		if got, ok := ParseRemote(url); !ok || got != "o-x/a.b" {
			t.Error(url, got)
		}
	}
	for _, url := range []string{"", "https://example.com/o/r", "/tmp/repo.git", "https://github.com/o", "git@github.com:o/..", "https://github.com.example/o/r"} {
		if _, ok := ParseRemote(url); ok {
			t.Error("accepted", url)
		}
	}
	a, b := NewToken(), NewToken()
	if a == b || len(a) != len("sbcloud-")+16 || Mark("p", a, 2) != "p\n\n[sb-cloud-job:"+a+" turn:2]" {
		t.Fatal(a, b)
	}
}

func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "switchboard", "cloud-jobs.json")
	if err := Update(path, func(s *Store) error {
		s.Repos["o/r"] = RepoCache{ETag: "x"}
		s.Add(Job{ID: "i", Token: "t", SessionID: "session_1", Repo: "O/R"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		path string
		mode os.FileMode
	}{{path, 0o600}, {filepath.Dir(path), 0o700}} {
		if info, err := os.Stat(p.path); err != nil || info.Mode().Perm() != p.mode {
			t.Fatal(p.path, err)
		}
	}
	s, err := Load(path)
	if err != nil || s.Find("i") == nil || s.Find("t") == nil || s.Find("session_1") == nil || s.Find("") != nil || len(s.Repos) != 0 {
		t.Fatal(s, err)
	}
}

func TestApplyMatching(t *testing.T) {
	s := &Store{Jobs: []Job{{ID: "a", Token: "ta", Repo: "o/r", Turn: 1, NextTurn: 3}, {ID: "b", Token: "tb", Repo: "o/other", Turn: 1, NextTurn: 2}}}
	rec := func(token string, turn int, session, event, stamp, msg string) hookRecord {
		return hookRecord{Token: token, Turn: turn, SessionID: session, Event: event, Timestamp: stamp, Message: msg}
	}
	records := []hookRecord{
		// Unlabelled first: it matches through the id the token record links.
		rec("", 0, "hook-a", "SessionStart", "2026-01-01T00:00:00Z", "started"),
		rec("ta", 1, "hook-a", "Stop", "2026-01-01T00:00:01Z", "done"),
		rec("ta", 1, "hook-a", "Stop", "2026-01-01T00:00:01Z", "done"),
		rec("ta", 9, "hook-a", "Stop", "2026-01-01T00:00:02Z", "turn never sent"),
		rec("tb", 1, "hook-b", "Stop", "2026-01-01T00:00:03Z", "other repository"),
		rec("", 0, "stranger", "Stop", "2026-01-01T00:00:04Z", "unknown session"),
	}
	if n := apply(s, "O/R", records, time.Unix(100, 0)); n != 2 {
		t.Fatal(n)
	}
	a := s.Jobs[0]
	if a.State != "ok" || a.HookSessionID != "hook-a" || len(a.Replies) != 2 || a.Replies[0].Event != "SessionStart" || len(s.Jobs[1].Replies) != 0 {
		t.Fatalf("%+v", a)
	}
	if apply(s, "o/r", records, time.Unix(200, 0)) != 0 || !s.Jobs[0].UpdatedAt.Equal(time.Unix(100, 0)) {
		t.Fatal("duplicates counted")
	}
	// A reply to a turn whose send timed out advances the job.
	if apply(s, "o/r", []hookRecord{rec("ta", 2, "hook-a", "Stop", "2026-01-01T00:01:00Z", strings.Repeat("é", maxReplyBytes))}, time.Unix(300, 0)) != 1 || s.Jobs[0].Turn != 2 || len(s.Jobs[0].Replies[2].Message) > maxReplyBytes+20 {
		t.Fatal("late turn")
	}
	// The reply list is bounded and dropped replies do not come back.
	var many []hookRecord
	for i := range maxReplies + 5 {
		many = append(many, rec("ta", 1, "hook-a", "Stop", time.Unix(int64(2e9)+int64(i), 0).UTC().Format(time.RFC3339), "m"))
	}
	apply(s, "o/r", many, time.Unix(400, 0))
	if len(s.Jobs[0].Replies) != maxReplies || apply(s, "o/r", many, time.Unix(500, 0)) != 0 {
		t.Fatal("bound")
	}
}

func TestParseIncludeAndCLITransport(t *testing.T) {
	for _, out := range []string{"HTTP/2.0 200 OK\r\nETag: W/\"e\"\r\n\r\n{\"a\":\"\\n\\n\"}", "HTTP/2.0 200 OK\nEtag: W/\"e\"\n\n{\"a\":\"\\n\\n\"}"} {
		r, ok := parseInclude([]byte(out))
		if !ok || r.Status != 200 || r.ETag != `W/"e"` || string(r.Body) != `{"a":"\n\n"}` {
			t.Fatalf("%v %+v", ok, r)
		}
	}
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	script := "#!/bin/sh\necho \"$@\" > " + dir + "/argv\ncat > " + dir + "/stdin\nprintf 'HTTP/2.0 304 Not Modified\\r\\nEtag: \"e\"\\r\\n\\r\\n'\necho private >&2\nexit 1\n"
	if err := os.WriteFile(gh, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := CLIGitHub{Path: gh, Env: os.Environ()}.Do(context.Background(), "POST", "/repos/o/r/hooks", `"e"`, []byte(`{"secret":"s3cr3t"}`))
	argv, _ := os.ReadFile(dir + "/argv")
	stdin, _ := os.ReadFile(dir + "/stdin")
	if err != nil || r.Status != 304 || r.ETag != `"e"` || strings.Contains(string(argv), "s3cr3t") || !strings.Contains(string(argv), `If-None-Match: "e"`) || !strings.Contains(string(argv), "-i") || !strings.Contains(string(stdin), "s3cr3t") {
		t.Fatal(r, err, string(argv))
	}
	if err := os.WriteFile(gh, []byte("#!/bin/sh\necho private >&2\nexit 4\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := (CLIGitHub{Path: gh}).Do(context.Background(), "GET", "/repos/o/r", "", nil); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal(err)
	}
}

func TestMergeSettings(t *testing.T) {
	old := []byte(`{"model":"m","big":12345678901234567890,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo <mine> && true"}]}],"PreToolUse":[]}}`)
	out, err := MergeSettings(old)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Model string
		Hooks map[string][]any
	}
	if json.Unmarshal(out, &doc) != nil || doc.Model != "m" || len(doc.Hooks["Stop"]) != 2 || len(doc.Hooks["SessionStart"]) != 1 || len(doc.Hooks["UserPromptSubmit"]) != 1 || doc.Hooks["PreToolUse"] == nil {
		t.Fatal(string(out))
	}
	if !strings.Contains(string(out), "12345678901234567890") || !strings.Contains(string(out), "echo <mine> && true") {
		t.Fatal("values changed:", string(out))
	}
	again, err := MergeSettings(out)
	if err != nil || string(again) != string(out) {
		t.Fatal("not idempotent")
	}
	for _, bad := range []string{"[]", "null", "{} {}", `{"hooks":[]}`, `{"hooks":{"Stop":{}}}`, "{"} {
		if _, err := MergeSettings([]byte(bad)); err == nil {
			t.Error("accepted", bad)
		}
	}
}

func run(t *testing.T, dir string, env []string, stdin, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(name, args, err)
	}
	return string(out)
}

// The installed hook, run as a cloud session would run it, against a local
// bare repository.
func TestHookScript(t *testing.T) {
	root := t.TempDir()
	bare, work, tmp := filepath.Join(root, "origin.git"), filepath.Join(root, "work"), filepath.Join(root, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	// No git identity is configured: the hook supplies a generic one.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "TMPDIR=" + tmp, "GIT_CONFIG_NOSYSTEM=1", "CLAUDE_PROJECT_DIR=" + work}
	git := func(args ...string) string { return run(t, work, env, "", "git", args...) }
	run(t, root, env, "", "git", "init", "-q", "--bare", "-b", "main", bare)
	run(t, root, env, "", "git", "clone", "-q", bare, work)
	git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	git("push", "-q", "origin", "HEAD:refs/heads/main")
	// Modules in the repository must not be imported by the hook.
	for _, file := range []string{"json.py", "re.py", "datetime.py"} {
		if err := os.WriteFile(filepath.Join(work, file), []byte("raise SystemExit(3)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, "staged"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "staged")
	before := git("status", "--porcelain") + git("rev-parse", "HEAD") + git("symbolic-ref", "HEAD")

	script := filepath.Join(root, "hook.sh")
	if err := os.WriteFile(script, HookScript, 0o700); err != nil {
		t.Fatal(err)
	}
	hook := func(force bool, input map[string]any) {
		t.Helper()
		e := env
		if force {
			e = append(append([]string{}, env...), "SB_CLOUD_HOOK_FORCE=1")
		}
		b, _ := json.Marshal(input)
		if out := run(t, work, e, string(b), "bash", script); out != "" {
			t.Fatal("hook wrote to stdout:", out)
		}
	}
	hasBranch := func() bool { return run(t, bare, env, "", "git", "for-each-ref", "refs/heads/replies") != "" }
	const token = "sbcloud-0123456789abcdef"
	transcript := filepath.Join(root, "transcript.jsonl")
	lines := []string{
		`{"type":"user","message":{"content":"task\n\n[sb-cloud-job:` + token + ` turn:2]"}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"[sb-cloud-job:sbcloud-ffffffffffffffff turn:9]"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"from the transcript"}]}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}

	hook(false, map[string]any{"hook_event_name": "SessionStart", "session_id": "s1"})
	hook(true, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "go\n\n[sb-cloud-job:" + token + " turn:1]"})
	// A session sb did not start reports no reply text.
	hook(true, map[string]any{"hook_event_name": "Stop", "session_id": "stranger", "last_assistant_message": "private"})
	if hasBranch() {
		t.Fatal("pushed without cause")
	}
	hook(true, map[string]any{"hook_event_name": "SessionStart", "session_id": "s1"})
	hook(true, map[string]any{"hook_event_name": "Stop", "session_id": "s1", "last_assistant_message": "first answer", "transcript_path": transcript})
	// No cache for this session: marker and message come from the transcript.
	hook(true, map[string]any{"hook_event_name": "Stop", "session_id": "../s2", "transcript_path": transcript})

	if after := git("status", "--porcelain") + git("rev-parse", "HEAD") + git("symbolic-ref", "HEAD"); after != before {
		t.Fatalf("working tree changed:\n%s\n%s", before, after)
	}
	files := run(t, bare, env, "", "git", "ls-tree", "-r", "--name-only", "replies")
	if files != "replies/___s2.jsonl\nreplies/s1.jsonl\n" {
		t.Fatalf("%q", files)
	}
	read := func(file string) []hookRecord {
		return parseRecords([]byte(run(t, bare, env, "", "git", "show", "replies:"+file)))
	}
	first, second := read("replies/s1.jsonl"), read("replies/___s2.jsonl")
	if len(first) != 2 || first[0].Event != "SessionStart" || first[0].Message != "started" || first[1].Message != "first answer" || first[1].Token != token || first[1].Turn != 1 {
		t.Fatalf("%+v", first)
	}
	if len(second) != 1 || second[0].Message != "from the transcript" || second[0].Token != token || second[0].Turn != 2 {
		t.Fatalf("%+v", second)
	}
	author := run(t, bare, env, "", "git", "log", "-1", "--format=%an <%ae>", "replies")
	if author != "sb cloud hook <sb-cloud-hook@users.noreply.invalid>\n" {
		t.Fatal(author)
	}
	// An unreachable remote still exits 0.
	git("remote", "set-url", "origin", filepath.Join(root, "missing"))
	hook(true, map[string]any{"hook_event_name": "Stop", "session_id": "s1", "last_assistant_message": "lost"})
}

func TestRecordProjection(t *testing.T) {
	j := Job{ID: "i", Repo: "o/r", Turn: 1, Replies: []jobs.CloudReply{{Turn: 1, Event: "Stop"}}}
	j.Refresh()
	want := jobs.Record{ID: "i", Repo: "o/r", Job: "cloud", State: "ok", Summary: "turn 1 replied", Replies: j.Replies}
	want.UpdatedAt = j.UpdatedAt.UTC()
	if got := j.Record(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
}
