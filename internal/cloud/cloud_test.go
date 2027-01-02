package cloud

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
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
	// Later than every record below.
	now := time.Date(2034, 1, 1, 0, 0, 0, 0, time.UTC)
	if n := apply(s, "O/R", records, now); n != 2 {
		t.Fatal(n)
	}
	a := s.Jobs[0]
	if a.State != "ok" || a.HookSessionID != "hook-a" || len(a.Replies) != 2 || a.Replies[0].Event != "SessionStart" || len(s.Jobs[1].Replies) != 0 {
		t.Fatalf("%+v", a)
	}
	if apply(s, "o/r", records, now.Add(time.Second)) != 0 || !s.Jobs[0].UpdatedAt.Equal(now) {
		t.Fatal("duplicates counted")
	}
	// A reply to a turn whose send timed out advances the job.
	if apply(s, "o/r", []hookRecord{rec("ta", 2, "hook-a", "Stop", "2026-01-01T00:01:00Z", strings.Repeat("é", maxReplyBytes))}, now) != 1 || s.Jobs[0].Turn != 2 || len(s.Jobs[0].Replies[2].Message) > maxReplyBytes+20 {
		t.Fatal("late turn")
	}
	// The reply list is bounded and dropped replies do not come back.
	var many []hookRecord
	for i := range maxReplies + 5 {
		many = append(many, rec("ta", 1, "hook-a", "Stop", time.Unix(int64(2e9)+int64(i), 0).UTC().Format(time.RFC3339), "m"))
	}
	apply(s, "o/r", many, now)
	if len(s.Jobs[0].Replies) != maxReplies || apply(s, "o/r", many, now) != 0 {
		t.Fatal("bound")
	}
}

func stopRecord(token string, turn int, stamp time.Time, msg string) hookRecord {
	return hookRecord{Token: token, Turn: turn, SessionID: "hook-a", Event: "Stop", Timestamp: stamp.UTC().Format(time.RFC3339), Message: msg}
}

func TestApplyIgnoresFutureRecords(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	s := &Store{Jobs: []Job{{ID: "a", Token: "ta", Repo: "o/r", Turn: 1, NextTurn: 2}}}
	if apply(s, "o/r", []hookRecord{stopRecord("ta", 1, now.Add(maxSkew+time.Minute), "future")}, now) != 0 {
		t.Fatal("future record counted")
	}
	if j := s.Jobs[0]; len(j.Replies) != 0 || j.RepliedTurn != 0 || j.HookSessionID != "" {
		t.Fatalf("%+v", j)
	}
	if apply(s, "o/r", []hookRecord{stopRecord("ta", 1, now.Add(time.Minute), "skewed")}, now) != 1 {
		t.Fatal("small skew rejected")
	}
}

func TestApplyCompletionOutlivesReplyList(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	real := stopRecord("ta", 2, now.Add(-time.Hour), "real")
	// Later records for an earlier turn, including ones sharing a timestamp.
	var forged []hookRecord
	for i := range maxReplies {
		forged = append(forged, stopRecord("ta", 1, now.Add(-time.Minute), "forged "+strconv.Itoa(i)))
	}
	for name, batches := range map[string][][]hookRecord{
		"real first":   {{real}, forged},
		"forged first": {forged, {real}},
	} {
		s := &Store{Jobs: []Job{{ID: "a", Token: "ta", Repo: "o/r", Turn: 2, NextTurn: 3}}}
		for _, records := range batches {
			apply(s, "o/r", records, now)
		}
		j := s.Jobs[0]
		if j.State != "ok" || !j.Replied(2) || j.RepliedTurn != 2 || len(j.Replies) != maxReplies {
			t.Fatal(name, j.State, j.RepliedTurn, len(j.Replies))
		}
	}
	// Equal timestamps: reading the same file again changes nothing.
	s := &Store{Jobs: []Job{{ID: "a", Token: "ta", Repo: "o/r", Turn: 1, NextTurn: 2}}}
	all := append(forged, stopRecord("ta", 1, now.Add(-time.Minute), "one more"))
	apply(s, "o/r", all, now)
	kept := slices.Clone(s.Jobs[0].Replies)
	if apply(s, "o/r", all, now) != 0 || !slices.Equal(kept, s.Jobs[0].Replies) {
		t.Fatal("evicted replies came back")
	}
}

func TestLoadDerivesRepliedTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloud-jobs.json")
	old := `{"jobs":[{"id":"a","turn":2,"next_turn":3,"state":"ok","replies":[{"turn":2,"hook_event_name":"Stop","timestamp":"2026-01-01T00:00:00Z","message":"m"},{"turn":3,"hook_event_name":"SessionStart","timestamp":"2026-01-01T00:00:01Z","message":"started"}]}]}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(path)
	if err != nil || s.Jobs[0].RepliedTurn != 2 || !s.Jobs[0].Replied(2) || s.Jobs[0].Replied(3) || s.Jobs[0].Replied(0) {
		t.Fatalf("%+v %v", s.Jobs, err)
	}
	s.Jobs[0].Refresh()
	if s.Jobs[0].State != "ok" {
		t.Fatal(s.Jobs[0].State)
	}
}

// treeGitHub serves a replies branch whose files report the given sizes.
type treeGitHub struct {
	rev   int
	files map[string]string
	sizes map[string]int64 // overrides the content length
	huge  map[string]bool  // the blob fetch is over maxAPIBody
	blobs []string
}

func (g *treeGitHub) Do(_ context.Context, _, path, etag string, _ []byte) (Response, error) {
	names := slices.Sorted(maps.Keys(g.files))
	sha := func(name string) string {
		return fmt.Sprintf("%040x", 1000*len(g.files[name])+slices.Index(names, name))
	}
	var body any
	switch {
	case strings.HasSuffix(path, "/ref/heads/replies"):
		tag := strconv.Itoa(g.rev)
		if etag == tag {
			return Response{Status: 304}, nil
		}
		b, _ := json.Marshal(map[string]any{"ref": repliesRef, "object": map[string]string{"sha": fmt.Sprintf("%040x", g.rev+1)}})
		return Response{Status: 200, ETag: tag, Body: b}, nil
	case strings.Contains(path, "/trees/"):
		var tree []map[string]any
		for _, name := range names {
			size, ok := g.sizes[name]
			if !ok {
				size = int64(len(g.files[name]))
			}
			tree = append(tree, map[string]any{"path": name, "type": "blob", "sha": sha(name), "size": size})
		}
		body = map[string]any{"tree": tree}
	default:
		for _, name := range names {
			if strings.HasSuffix(path, sha(name)) {
				g.blobs = append(g.blobs, name)
				if g.huge[name] {
					return Response{}, errTooLarge
				}
				body = map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(g.files[name]))}
			}
		}
	}
	b, _ := json.Marshal(body)
	return Response{Status: 200, Body: b}, nil
}

func TestPollSkipsOversizedFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloud-jobs.json")
	if err := Update(path, func(s *Store) error {
		s.Add(Job{ID: "a", Token: "ta", Repo: "o/r", HookSessionID: "big.session", Turn: 1, NextTurn: 2})
		s.Add(Job{ID: "b", Token: "tb", Repo: "o/r", Turn: 1, NextTurn: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now
	line := func(token string) string {
		b, _ := json.Marshal(stopRecord(token, 1, now().Add(-time.Minute), "done"))
		return string(b) + "\n"
	}
	big, surprise := "replies/big_session.jsonl", "replies/surprise.jsonl"
	gh := &treeGitHub{
		files: map[string]string{big: "x", "replies/fine.jsonl": line("tb"), surprise: "xx"},
		sizes: map[string]int64{big: maxReplyFile + 1},
		huge:  map[string]bool{surprise: true},
	}
	want := []SkippedFile{{Path: big, Size: maxReplyFile + 1}, {Path: surprise, Size: 2}}
	poll := func(status string, replies int, blobs ...string) {
		t.Helper()
		gh.blobs = nil
		r, err := Poll(context.Background(), gh, path, "o/r", now)
		if err != nil || r.Status != status || r.NewReplies != replies || !slices.Equal(r.Skipped, want) || !slices.Equal(gh.blobs, blobs) {
			t.Fatalf("%+v %v %v", r, err, gh.blobs)
		}
	}
	poll("updated", 1, "replies/fine.jsonl", surprise)
	s, _ := Load(path)
	a, b := s.Find("a"), s.Find("b")
	if b.State != "ok" || a.SkippedFile != big || !strings.Contains(a.Summary, "too large") || b.SkippedFile != "" {
		t.Fatalf("%+v %+v", a, b)
	}
	// Unchanged branch, then a moved one: neither file is fetched again.
	poll("not_modified", 0)
	gh.rev++
	poll("updated", 0)
	// The note goes once the file is small enough to read.
	gh.rev++
	gh.files[big], gh.sizes = line("ta"), nil
	want = want[1:]
	poll("updated", 1, big)
	s, _ = Load(path)
	if a = s.Find("a"); a.SkippedFile != "" || a.State != "ok" || a.Summary != "turn 1 replied" {
		t.Fatalf("%+v", a)
	}
}

func TestHTTPTransportReportsTooLarge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, maxAPIBody+1))
	}))
	defer server.Close()
	if _, err := (HTTPGitHub{BaseURL: server.URL}).Do(context.Background(), "GET", "/repos/o/r", "", nil); !errors.Is(err, errTooLarge) {
		t.Fatal(err)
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
	// The job prompt is reported at once: it shows that the session started it.
	sent := parseRecords([]byte(run(t, bare, env, "", "git", "show", "replies:replies/s1.jsonl")))
	if len(sent) != 1 || sent[0].Event != promptEvent || sent[0].Token != token || sent[0].Turn != 1 || sent[0].Hook != hookVersion || sent[0].Message != "" {
		t.Fatalf("%+v", sent)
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
	first = first[1:]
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
	// The next turn is appended to a file clean rewrote to its latest reply.
	all := run(t, bare, env, "", "git", "show", "replies:replies/s1.jsonl")
	kept := strings.Join(strings.SplitAfter(all, "\n")[2:], "")
	git("fetch", "-q", "origin", "refs/heads/replies")
	tip := strings.TrimSpace(git("rev-parse", "FETCH_HEAD"))
	index := append(append([]string{}, env...), "GIT_INDEX_FILE="+filepath.Join(root, "index"), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	blob := strings.TrimSpace(run(t, work, env, kept, "git", "hash-object", "-w", "--stdin"))
	run(t, work, index, "", "git", "read-tree", tip)
	run(t, work, index, "", "git", "update-index", "--cacheinfo", "100644,"+blob+",replies/s1.jsonl")
	tree := strings.TrimSpace(run(t, work, index, "", "git", "write-tree"))
	commit := strings.TrimSpace(run(t, work, index, "", "git", "commit-tree", tree, "-p", tip, "-m", "clean"))
	git("push", "-q", "origin", commit+":refs/heads/replies")
	hook(true, map[string]any{"hook_event_name": "Stop", "session_id": "s1", "last_assistant_message": "later answer"})
	if got := read("replies/s1.jsonl"); len(got) != 2 || got[0].Message != "first answer" || got[1].Message != "later answer" {
		t.Fatalf("%+v", got)
	}
	// An unreachable remote still exits 0.
	git("remote", "set-url", "origin", filepath.Join(root, "missing"))
	hook(true, map[string]any{"hook_event_name": "Stop", "session_id": "s1", "last_assistant_message": "lost"})
}

func TestHookCacheDirectory(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "hook.sh")
	if err := os.WriteFile(script, HookScript, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := func(name string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// prompt runs the hook on a marked prompt, which caches the job.
	prompt := func(env ...string) {
		t.Helper()
		env = append([]string{"PATH=" + os.Getenv("PATH"), "SB_CLOUD_HOOK_FORCE=1", "TMPDIR=" + dir("tmp", 0o700)}, env...)
		input := `{"hook_event_name":"UserPromptSubmit","session_id":"s1","prompt":"[sb-cloud-job:sbcloud-0123456789abcdef turn:1]"}`
		if out := run(t, root, env, input, "bash", "-c", `umask 022; exec bash "$0"`, script); out != "" {
			t.Fatal(out)
		}
	}
	empty := func(path string) bool {
		entries, err := os.ReadDir(path)
		return err == nil && len(entries) == 0
	}
	check := func(cache string) {
		t.Helper()
		for path, mode := range map[string]os.FileMode{cache: 0o700, filepath.Join(cache, "s1.job"): 0o600} {
			info, err := os.Lstat(path)
			if err != nil || info.Mode().Perm() != mode {
				t.Fatal(path, info, err)
			}
		}
		if entries, _ := os.ReadDir(cache); len(entries) != 1 {
			t.Fatal("left temporary files", entries)
		}
	}
	runtime, home := dir("runtime", 0o700), dir("home", 0o700)
	prompt("XDG_RUNTIME_DIR="+runtime, "HOME="+home)
	check(filepath.Join(runtime, "sb-cloud-hook"))
	if !empty(home) || !empty(filepath.Join(root, "tmp")) {
		t.Fatal("wrote outside the runtime directory")
	}
	prompt("XDG_RUNTIME_DIR="+filepath.Join(root, "missing"), "HOME="+home)
	check(filepath.Join(home, ".sb-cloud-hook"))

	// A symlink in place of the directory is not written through.
	linked, target := dir("linked", 0o700), dir("target", 0o700)
	if err := os.Symlink(target, filepath.Join(linked, "sb-cloud-hook")); err != nil {
		t.Fatal(err)
	}
	prompt("XDG_RUNTIME_DIR=" + linked)
	if !empty(target) {
		t.Fatal("followed a directory symlink")
	}
	// Nor is a directory others can write to.
	for name, mode := range map[string]os.FileMode{"group": 0o720, "world": 0o702} {
		parent := dir(name, 0o700)
		shared := dir(filepath.Join(name, "sb-cloud-hook"), mode)
		prompt("XDG_RUNTIME_DIR=" + parent)
		if !empty(shared) {
			t.Fatal("used a shared directory", name)
		}
	}
	// A symlink in place of a cache file is replaced, not followed.
	victim := filepath.Join(root, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(runtime, "sb-cloud-hook")
	if err := os.Remove(filepath.Join(cache, "s1.job")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(cache, "s1.job")); err != nil {
		t.Fatal(err)
	}
	prompt("XDG_RUNTIME_DIR=" + runtime)
	check(cache)
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("wrote through a symlink: %q", b)
	}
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

// An unlabelled reply of a session several jobs share is not guessed at, even
// when only one of them has linked the hook session id.
func TestApplySharedSession(t *testing.T) {
	now := time.Now().UTC()
	s := &Store{Jobs: []Job{
		{ID: "a", Token: "ta", Repo: "o/r", SessionID: "session_1", HookSessionID: "hook", Turn: 1, NextTurn: 2},
		{ID: "b", Token: "tb", Repo: "o/r", SessionID: "session_1", Turn: 1, NextTurn: 2},
	}}
	for _, id := range []string{"hook", "session_1"} {
		r := stopRecord("", 1, now, "whose?")
		r.SessionID = id
		if apply(s, "o/r", []hookRecord{r}, now) != 0 || len(s.Jobs[0].Replies)+len(s.Jobs[1].Replies) != 0 {
			t.Fatal(id, s.Jobs)
		}
	}
}

// The Stop line says what reusing the checkout would lose.
func TestHookScriptReportsWork(t *testing.T) {
	root := t.TempDir()
	bare, work, other := filepath.Join(root, "origin.git"), filepath.Join(root, "work"), filepath.Join(root, "other")
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "GIT_CONFIG_NOSYSTEM=1", "CLAUDE_PROJECT_DIR=" + work, "SB_CLOUD_HOOK_FORCE=1"}
	in := func(dir string, args ...string) string {
		t.Helper()
		return run(t, dir, env, "", "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	}
	git := func(args ...string) string { t.Helper(); return in(work, args...) }
	commit := func(dir string) { t.Helper(); in(dir, "commit", "-q", "--allow-empty", "-m", "c") }
	in(root, "init", "-q", "--bare", "-b", "main", bare)
	in(root, "clone", "-q", bare, work)
	commit(work)
	git("push", "-q", "origin", "HEAD:refs/heads/main")
	script := filepath.Join(root, "hook.sh")
	if err := os.WriteFile(script, HookScript, 0o700); err != nil {
		t.Fatal(err)
	}
	const token = "sbcloud-0123456789abcdef"
	hook := func(input map[string]any) {
		t.Helper()
		b, _ := json.Marshal(input)
		run(t, work, env, string(b), "bash", script)
	}
	hook(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "[sb-cloud-job:" + token + " turn:1]"})
	report := func() Work {
		t.Helper()
		hook(map[string]any{"hook_event_name": "Stop", "session_id": "s1", "last_assistant_message": "done"})
		records := parseRecords([]byte(run(t, bare, env, "", "git", "show", "replies:replies/s1.jsonl")))
		last := records[len(records)-1]
		if last.Work == nil {
			t.Fatalf("%+v", last)
		}
		return *last.Work
	}
	head := func() string { return strings.TrimSpace(git("rev-parse", "HEAD")) }
	check := func(name string, safe bool, change func(Work) bool) {
		t.Helper()
		w := report()
		if w.Safe() != safe || w.Head != head() || !change(w) {
			t.Fatalf("%s: %+v", name, w)
		}
	}
	check("clean", true, func(w Work) bool { return w.Branch == "main" && w.Pushed })

	// A review of an old commit is safe after main has moved on, whether or not
	// this checkout knows the new tip.
	in(root, "clone", "-q", bare, other)
	commit(other)
	in(other, "push", "-q", "origin", "main")
	git("checkout", "-q", "--detach")
	check("behind", true, func(w Work) bool { return w.Branch == "" })
	git("checkout", "-q", "main")

	if err := os.WriteFile(filepath.Join(work, "private-name"), []byte("private-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("untracked", false, func(w Work) bool { return w.Uncommitted == 1 && w.Pushed })
	if got := run(t, bare, env, "", "git", "show", "replies:replies/s1.jsonl"); strings.Contains(got, "private") {
		t.Fatal(got)
	}
	git("add", "private-name")
	git("stash", "-q")
	check("stash", false, func(w Work) bool { return w.Stashes == 1 && w.Uncommitted == 0 })
	git("stash", "drop", "-q")

	git("checkout", "-q", "-b", "fix")
	commit(work)
	check("unpushed head", false, func(w Work) bool { return !w.Pushed && w.Branch == "fix" })
	git("checkout", "-q", "main")
	check("unpushed branch", false, func(w Work) bool { return w.Pushed && w.UnpushedBranches == 1 })
	git("push", "-q", "origin", "fix")
	check("pushed branch", true, func(w Work) bool { return w.UnpushedBranches == 0 })

	tree := filepath.Join(root, "tree")
	git("worktree", "add", "-q", "--detach", tree)
	check("clean worktree", true, func(w Work) bool { return w.UnsafeWorktrees == 0 })
	commit(tree)
	check("worktree commit", false, func(w Work) bool { return w.UnsafeWorktrees == 1 })
	git("worktree", "remove", "--force", tree)

	// A tracking ref that outlived its branch does not count as pushed.
	git("checkout", "-q", "fix")
	run(t, bare, env, "", "git", "update-ref", "-d", "refs/heads/fix")
	check("deleted branch", false, func(w Work) bool { return !w.Pushed })

	// Without origin the state cannot be told, and no report is made.
	git("remote", "set-url", "origin", filepath.Join(root, "missing"))
	hook(map[string]any{"hook_event_name": "Stop", "session_id": "s1", "last_assistant_message": "done"})
}
