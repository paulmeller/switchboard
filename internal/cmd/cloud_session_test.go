package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"switchboard/internal/cloud"
)

// start runs sb cloud claude on claude/work and returns the new job and the
// arguments claude got.
func (r *cloudRig) start(code int, extra ...string) (cloud.Job, string) {
	r.t.Helper()
	calls := filepath.Join(r.home, "calls")
	_ = os.Remove(calls)
	before := map[string]bool{}
	for _, j := range r.store().Jobs {
		before[j.ID] = true
	}
	r.want(code, append([]string{"cloud", "claude", "work", "--cwd", r.repo, "--prompt", "task"}, extra...)...)
	var job cloud.Job
	for _, j := range r.store().Jobs {
		if !before[j.ID] {
			job = j
		}
	}
	return job, r.read(calls)
}

func (r *cloudRig) store() cloud.Store {
	r.t.Helper()
	s, err := cloud.Load(r.app.cloudPath())
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *cloudRig) shared() cloud.SharedSession {
	r.t.Helper()
	s := r.store()
	v, ok := s.Shared("o/r", "claude/work")
	if !ok {
		r.t.Fatal("no stored session", s.Sessions)
	}
	return v
}

func (r *cloudRig) flag(name string, on bool) {
	r.t.Helper()
	if on {
		r.write(filepath.Join(r.home, name), "")
	} else if err := os.Remove(filepath.Join(r.home, name)); err != nil {
		r.t.Fatal(err)
	}
}

func followUp(job cloud.Job, session string) string {
	return "account=claude/work\nleak=\n<-p>\n<task\n\n[sb-cloud-job:" + job.Token + " turn:1]>\n<--cloud>\n<" + session + ">\n<--output-format>\n<json>\n"
}

func TestCloudSessionReuse(t *testing.T) {
	r := newCloudRig(t)
	first, argv := r.start(0)
	if !strings.Contains(argv, "<--name>\n<sb: o/r>\n<--cloud>\n") || r.shared().SessionID != "session_01" || r.shared().JobsSent != 1 {
		t.Fatal(argv, r.shared())
	}

	// The next job is queued into the same session, although the first has no
	// reply yet: no second session.
	dry := r.want(0, "--json", "--dry-run", "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "private")
	if dry["session"] != "reuse" || dry["session_id"] != "session_01" || strings.Contains(r.out.String(), "private") {
		t.Fatal(r.out.String())
	}
	if first.State != "running" {
		t.Fatal(first)
	}
	second, argv := r.start(0)
	if argv != followUp(second, "session_01") {
		t.Fatalf("argv %q", argv)
	}
	if second.Token == first.Token || second.SessionID != first.SessionID || second.SessionURL != first.SessionURL || second.Title != first.Title || second.Turn != 1 || second.NextTurn != 2 || r.shared().JobsSent != 2 {
		t.Fatalf("%+v %+v", second, r.shared())
	}

	// Each job keeps its own token and turn, so replies stay apart.
	r.gh.set("replies/hook-1.jsonl", reply(first.Token, 1, "one")+reply(second.Token, 1, "two"))
	r.want(0, "cloud", "poll", "--job", second.Token)
	s := r.store()
	if a, b := s.Find(first.ID), s.Find(second.ID); len(a.Replies) != 1 || a.Replies[0].Message != "one" || len(b.Replies) != 1 || b.Replies[0].Message != "two" || a.State != "ok" || b.State != "ok" {
		t.Fatalf("%+v %+v", a, b)
	}

	// A send counts as use of the session, not as another job.
	old := r.shared()
	time.Sleep(10 * time.Millisecond)
	r.want(0, "cloud", "send", first.ID, "--prompt", "more")
	if got := r.shared(); got.JobsSent != 2 || !got.LastUsed.After(old.LastUsed) {
		t.Fatal(got)
	}

	// Another account has its own session.
	r.write(filepath.Join(r.home, "next"), "session_02")
	r.want(0, "cloud", "claude", "personal", "--cwd", r.repo, "--prompt", "task")
	s = r.store()
	if got := s.ListShared("O/R", ""); len(got) != 2 || got[0].Account != "claude/personal" || got[0].SessionID != "session_02" || got[1].SessionID != "session_01" {
		t.Fatal(got)
	}

	// --new-session replaces the stored one.
	third, argv := r.start(0, "--new-session")
	if strings.Contains(argv, "<-p>") || !strings.Contains(argv, "<--name>\n<sb: o/r>\n") || third.SessionID != "session_02" || r.shared().SessionID != "session_02" || r.shared().JobsSent != 1 {
		t.Fatal(argv, r.shared())
	}
}

// A clear failure falls back to one new session.
func TestCloudSessionFallback(t *testing.T) {
	for _, mode := range []string{"fail", "refuse"} {
		r := newCloudRig(t)
		first, _ := r.start(0)
		r.flag(mode, true)
		r.write(filepath.Join(r.home, "next"), "session_02")
		job, argv := r.start(0)
		if strings.Count(argv, "<-p>") != 1 || strings.Count(argv, "<--name>") != 1 || !strings.HasPrefix(argv, followUp(job, "session_01")) {
			t.Fatalf("%s argv %q", mode, argv)
		}
		if job.SessionID != "session_02" || job.Turn != 1 || r.shared().SessionID != "session_02" || r.shared().JobsSent != 1 || len(r.store().Jobs) != 2 || strings.Contains(r.diag.String(), "private-failure") {
			t.Fatal(mode, job, r.shared(), r.diag.String())
		}
		if s := r.store(); s.Find(first.ID) == nil {
			t.Fatal("old job lost")
		}
		// When the new session fails too, the stored one is kept.
		r.write(filepath.Join(r.bin, "claude"), "#!/bin/sh\necho \"$1\" >> \"$HOME/tries\"\nexit 1\n")
		r.start(1)
		if got := r.read(filepath.Join(r.home, "tries")); got != "-p\n--name\n" || r.shared().SessionID != "session_02" || len(r.store().Jobs) != 2 {
			t.Fatal(mode, got, r.shared())
		}
	}
}

// When the message may have arrived, no second session is started.
func TestCloudSessionNoFallbackWhenUnknown(t *testing.T) {
	for _, mode := range []string{"hang", "garbled", "killed"} {
		r := newCloudRig(t)
		r.start(0)
		r.flag(mode, true)
		if mode == "hang" {
			r.app.cloudTimeout = 300 * time.Millisecond
		}
		job, argv := r.start(1)
		if strings.Contains(argv, "<--name>") || argv != followUp(job, "session_01") {
			t.Fatalf("%s argv %q", mode, argv)
		}
		if job.State != "running" || job.Turn != 0 || job.NextTurn != 2 || job.Summary != "delivery of turn 1 unconfirmed" || r.shared().SessionID != "session_01" || r.shared().JobsSent != 1 {
			t.Fatal(mode, job, r.shared())
		}
		if got := r.diag.String(); !strings.Contains(got, "no new session was started") || !strings.Contains(got, job.ID) || strings.Contains(got, "private-failure") {
			t.Fatal(mode, got)
		}
		// A reply that does arrive still finds the job.
		r.gh.set("replies/hook-1.jsonl", reply(job.Token, 1, "late"))
		r.want(0, "cloud", "poll")
		s := r.store()
		if got := s.Find(job.ID); got.State != "ok" || got.Turn != 1 {
			t.Fatal(mode, got)
		}
	}
}

func TestCloudSessionListAndReset(t *testing.T) {
	r := newCloudRig(t)
	if doc := r.want(0, "--json", "cloud", "session"); len(doc["sessions"].([]any)) != 0 {
		t.Fatal(r.out.String())
	}
	job, _ := r.start(0)
	r.want(0, "cloud", "claude", "personal", "--cwd", r.repo, "--prompt", "task")
	if err := cloud.Update(r.app.cloudPath(), func(s *cloud.Store) error {
		s.SetShared(cloud.SharedSession{Repo: "o/other", Account: "claude/work", SessionID: "session_09"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	count := func(key string, args ...string) int {
		t.Helper()
		return len(r.want(0, append([]string{"--json", "cloud", "session"}, args...)...)[key].([]any))
	}
	if count("sessions") != 3 || count("sessions", "--repo", "O/R") != 2 || count("sessions", "--cwd", r.repo) != 2 || count("sessions", "--account", "claude/work") != 2 {
		t.Fatal(r.out.String())
	}
	one := r.want(0, "--json", "cloud", "session", "--repo", "o/r", "--account", "claude/work")["sessions"].([]any)[0].(map[string]any)
	if one["repo"] != "o/r" || one["account"] != "claude/work" || one["session_id"] != "session_01" || one["session_url"] != "https://claude.ai/code/session_01" || one["jobs_sent"] != 1.0 || one["last_used"] == "" {
		t.Fatal(one)
	}
	r.want(0, "cloud", "session", "--repo", "o/r")
	if !strings.Contains(r.out.String(), "o/r\tclaude/work\tsession_01\thttps://claude.ai/code/session_01\tjobs 1\t") {
		t.Fatal(r.out.String())
	}
	for _, args := range [][]string{
		{"cloud", "session", "--repo", "bad"},
		{"cloud", "session", "--cwd", r.repo, "--repo", "o/x"},
		{"cloud", "session", "--account", "claude/nobody"},
		{"--stop-at", "50", "cloud", "session"},
	} {
		r.want(2, args...)
	}

	state := r.read(r.app.cloudPath())
	if count("forgotten", "--reset", "--repo", "o/r", "--dry-run") != 2 || r.read(r.app.cloudPath()) != state {
		t.Fatal("dry run", r.out.String())
	}
	calls := r.read(filepath.Join(r.home, "calls"))
	r.want(0, "cloud", "session", "--reset", "--repo", "o/r", "--account", "claude/work")
	if !strings.Contains(r.out.String(), "forgot\to/r\tclaude/work\t") || !strings.Contains(r.out.String(), "archive in the Claude app") {
		t.Fatal(r.out.String())
	}
	s := r.store()
	if left := s.ListShared("", ""); len(left) != 2 || left[0].Repo != "o/other" || left[1].Account != "claude/personal" || s.Find(job.ID) == nil {
		t.Fatal(left)
	}
	if r.read(filepath.Join(r.home, "calls")) != calls {
		t.Fatal("reset ran claude")
	}
	if count("forgotten", "--reset", "--repo", "o/r", "--account", "claude/work") != 0 {
		t.Fatal(r.out.String())
	}
	// The next job starts fresh.
	if _, argv := r.start(0); strings.Contains(argv, "<-p>") {
		t.Fatal(argv)
	}
}

// Reset without --repo takes the repository of the current directory.
func TestCloudSessionResetNeedsRepo(t *testing.T) {
	r := newCloudRig(t)
	r.start(0)
	r.want(2, "cloud", "session", "--reset", "--cwd", r.home)
	t.Chdir(r.home)
	r.want(2, "cloud", "session", "--reset")
	r.shared()
	t.Chdir(r.repo)
	r.want(0, "cloud", "session", "--reset")
	if s := r.store(); len(s.Sessions) != 0 {
		t.Fatal(s.Sessions)
	}
}

func TestCloudSessionAmbiguousID(t *testing.T) {
	r := newCloudRig(t)
	first, _ := r.start(0)
	r.want(0, "cloud", "poll", "--job", "session_01")
	second, _ := r.start(0)
	calls := r.read(filepath.Join(r.home, "calls"))
	for _, args := range [][]string{
		{"cloud", "send", "session_01", "--prompt", "x"},
		{"cloud", "poll", "--job", "session_01"},
	} {
		r.want(2, args...)
		if got := r.diag.String(); !strings.Contains(got, "ambiguous") || !strings.Contains(got, first.ID) || !strings.Contains(got, second.ID) {
			t.Fatal(got)
		}
	}
	if r.read(filepath.Join(r.home, "calls")) != calls {
		t.Fatal("sent")
	}
	r.want(0, "cloud", "poll", "--job", first.ID)
	r.want(0, "cloud", "send", second.Token, "--prompt", "x")
}

// A shared reply file holds several jobs: each keeps its own latest reply.
func TestCloudSessionClean(t *testing.T) {
	r := newCloudRig(t)
	const path = "replies/hook-1.jsonl"
	// The first SessionStart may be unlabelled.
	started := strings.Replace(hookLine("", 0, "started"), `"job_token":"",`, "", 1)
	first, _ := r.start(0)
	r.want(0, "cloud", "send", first.ID, "--prompt", "two")
	second, _ := r.start(0)
	third, _ := r.start(0)
	r.want(0, "cloud", "send", third.ID, "--prompt", "two")
	a1, a2 := reply(first.Token, 1, "a1"), reply(first.Token, 2, "a2")
	b1 := reply(second.Token, 1, "b1")
	c1 := reply(third.Token, 1, "c1")
	// The first job's latest reply is older than the second's.
	a1 = strings.Replace(a1, "00:16:41", "00:16:30", 1)
	a2 = strings.Replace(a2, "00:16:42", "00:16:35", 1)
	c1 = hookLine(third.Token, 0, "started") + c1
	r.gh.set(path, started+a1+a2+b1+c1)
	r.gh.set("README.md", "keep")
	r.want(0, "cloud", "poll")

	// The third job is unfinished: all of its replies stay.
	doc := r.want(0, "--json", "cloud", "clean", "--repo", "o/r")
	if got := cleaned(doc, "rewritten")[path]; !strings.Contains(got, "unfinished job "+third.ID) {
		t.Fatal(r.out.String())
	}
	if r.gh.files[path] != a2+b1+c1 {
		t.Fatalf("%q", r.gh.files[path])
	}
	r.want(0, "cloud", "poll")
	s := r.store()
	for _, id := range []string{first.ID, second.ID} {
		if s.Find(id).State != "ok" {
			t.Fatal(s.Find(id))
		}
	}
	if doc := r.want(0, "--json", "cloud", "clean", "--repo", "o/r"); !strings.Contains(cleaned(doc, "kept")[path], "is not finished") {
		t.Fatal(r.out.String())
	}
	doc = r.want(0, "--json", "jobs")
	if len(doc["jobs"].([]any)) != 3 {
		t.Fatal(r.out.String())
	}
}
