package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

func (r *cloudRig) job(id string) cloud.Job {
	r.t.Helper()
	s := r.store()
	j := s.Find(id)
	if j == nil {
		r.t.Fatal("no job", id, s.Jobs)
	}
	return *j
}

// sessions is the pool as "slot role session".
func (r *cloudRig) sessions() (out []string) {
	r.t.Helper()
	s := r.store()
	for _, v := range s.ListShared("", "claude/work", 0) {
		state, _ := s.SessionState(v)
		out = append(out, strings.Join([]string{string(rune('0' + v.Slot)), v.Role, v.SessionID, state}, " "))
	}
	return out
}

func (r *cloudRig) pool(want ...string) {
	r.t.Helper()
	if got := r.sessions(); !slices.Equal(got, want) {
		r.t.Fatalf("pool %q, want %q", got, want)
	}
}

func (r *cloudRig) flag(name string, on bool) {
	r.t.Helper()
	if on {
		r.write(filepath.Join(r.home, name), "")
	} else if err := os.Remove(filepath.Join(r.home, name)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *cloudRig) config(extra string) {
	r.t.Helper()
	r.write(filepath.Join(r.home, "config.toml"), "[classifier]\nprovider='off'\n[[tool_accounts]]\nid='claude/work'\ntoken_env='T1'\n[[tool_accounts]]\nid='claude/personal'\ntoken_env='T2'\n"+extra)
}

// age moves a job's last sign of life into the past.
func (r *cloudRig) age(id string, by time.Duration) {
	r.t.Helper()
	if err := cloud.Update(r.app.cloudPath(), func(s *cloud.Store) error {
		j := s.Find(id)
		j.SentAt = j.SentAt.Add(-by)
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
}

var pushed = map[string]any{"branch": "main", "head": "abc", "pushed": true, "uncommitted": 0, "stashes": 0, "unpushed_branches": 0, "unsafe_worktrees": 0}

// hookLine2 is a record of the current hook.
func hookLine2(job cloud.Job, turn int, event string, work map[string]any) string {
	record := map[string]any{"job_token": job.Token, "turn": turn, "session_id": "hook-" + job.Token, "hook_event_name": event, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": "", "hook": 2}
	if work != nil {
		record["work"] = work
	}
	b, _ := json.Marshal(record)
	return string(b) + "\n"
}

// answer publishes job's reply, reporting work, and polls it in.
func (r *cloudRig) answer(job cloud.Job, work map[string]any) {
	r.t.Helper()
	r.gh.set("replies/"+job.Token+".jsonl", hookLine2(job, r.job(job.ID).NextTurn-1, "Stop", work))
	r.want(0, "cloud", "poll")
}

func with(key string, value any) map[string]any {
	out := map[string]any{}
	for k, v := range pushed {
		out[k] = v
	}
	out[key] = value
	return out
}

func followUp(job cloud.Job, session string) string {
	return "account=claude/work\nleak=\n<-p>\n<task\n\n[sb-cloud-job:" + job.Token + " turn:1]>\n<--cloud>\n<" + session + ">\n<--output-format>\n<json>\n"
}

func TestCloudPool(t *testing.T) {
	r := newCloudRig(t)
	first, argv := r.start(0)
	if !strings.Contains(argv, "<--name>\n<sb: o/r 1>\n<--cloud>\n") || first.SessionID != "session_01" || first.Role != "build" {
		t.Fatal(argv, first)
	}
	// A busy session gets no new job: each opens its own slot.
	second, argv := r.start(0)
	if !strings.Contains(argv, "<sb: o/r 2>") || second.SessionID != "session_02" {
		t.Fatal(argv, second)
	}
	third, _ := r.start(0)
	r.pool("1 build session_01 busy", "2 build session_02 busy", "3 build session_03 busy")

	// Full: nothing is created or sent, and the exit code says so.
	state := r.read(r.app.cloudPath())
	dry := r.run("--dry-run", "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "task")
	if _, argv = r.start(4); argv != "" || dry != 4 || r.read(r.app.cloudPath()) != state {
		t.Fatal(argv, dry)
	}
	if got := r.diag.String(); !strings.Contains(got, "pool_size = 3") || !strings.Contains(got, first.ID) {
		t.Fatal(got)
	}

	// A launch polls by itself, so an answered job frees its session.
	r.gh.set("replies/a.jsonl", hookLine2(second, 1, "Stop", pushed))
	dryDoc := func() map[string]any {
		return r.want(0, "--json", "--dry-run", "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "s3cret words")
	}
	fourth, argv := r.start(0)
	if argv != followUp(fourth, "session_02") || !fourth.Reused {
		t.Fatalf("argv %q", argv)
	}
	// Of two free ones, the one used last.
	r.answer(third, pushed)
	r.answer(first, pushed)
	r.answer(fourth, pushed)
	state = r.read(r.app.cloudPath())
	if doc := dryDoc(); doc["session"] != "reuse" || doc["session_id"] != "session_02" || doc["slot"] != 2.0 || strings.Contains(r.out.String(), "s3cret") || r.read(r.app.cloudPath()) != state {
		t.Fatal(r.out.String())
	}
	r.want(0, "cloud", "send", third.ID, "--prompt", "more")
	r.answer(third, pushed)
	if doc := dryDoc(); doc["session_id"] != "session_03" {
		t.Fatal(r.out.String())
	}
}

func TestCloudPoolPerAccount(t *testing.T) {
	r := newCloudRig(t)
	r.config("[cloud]\npool_size=1\n")
	r.start(0)
	r.start(4)
	r.want(0, "cloud", "claude", "personal", "--cwd", r.repo, "--prompt", "task")
	if s := r.store(); len(s.ListShared("O/R", "", 0)) != 2 {
		t.Fatal(s.Sessions)
	}
}

// A session is reused only when nothing in it can be lost.
func TestCloudReuseOnlySafeWork(t *testing.T) {
	for name, work := range map[string]map[string]any{
		"unpushed":          with("pushed", false),
		"uncommitted":       with("uncommitted", 2),
		"stashes":           with("stashes", 1),
		"unpushed_branches": with("unpushed_branches", 1),
		"unsafe_worktrees":  with("unsafe_worktrees", 1),
		"unknown":           nil,
	} {
		r := newCloudRig(t)
		first, _ := r.start(0)
		r.answer(first, work)
		second, argv := r.start(0)
		if strings.Contains(argv, "<-p>") || second.SessionID != "session_02" {
			t.Fatal(name, argv)
		}
		state := cloud.SessionUnpushed
		if name == "unknown" {
			state = cloud.SessionUnknown
		}
		r.pool("1 build session_01 "+state, "2 build session_02 busy")
		r.want(0, "cloud", "session")
		text := map[string]string{cloud.SessionUnpushed: "holds unpushed work", cloud.SessionUnknown: "work state unknown"}[state]
		if !strings.Contains(r.out.String(), text) {
			t.Fatal(name, r.out.String())
		}
		// --reuse-unknown allows the unknown one, never known unpushed work.
		if name != "unknown" {
			r.config("[cloud]\npool_size=2\n")
			r.start(4)
			if got := r.diag.String(); !strings.Contains(got, "sb cloud send "+first.ID) || !strings.Contains(got, "--reset --slot 1") {
				t.Fatal(name, got)
			}
			r.config("")
		}
		third, argv := r.start(0, "--reuse-unknown")
		if reused := strings.Contains(argv, "<session_01>"); reused != (name == "unknown") {
			t.Fatal(name, argv, third)
		}
	}
}

// The old hook reports no checkout: sessions are not reused by themselves, and
// sb does not claim a job has not started.
func TestCloudOldAndNewHook(t *testing.T) {
	r := newCloudRig(t)
	r.config("[cloud]\npool_size=1\n")
	first, _ := r.start(0)
	if doc := r.want(0, "--json", "cloud", "poll"); strings.Contains(r.out.String(), `"started"`) {
		t.Fatal("claims to know", doc)
	}
	r.gh.set("replies/hook-1.jsonl", reply(first.Token, 1, "done"))
	r.want(0, "--json", "cloud", "poll")
	if !strings.Contains(r.out.String(), `"started":true`) || r.job(first.ID).State != "ok" {
		t.Fatal(r.out.String())
	}
	r.start(4)
	if got := r.diag.String(); !strings.Contains(got, "work state unknown") || !strings.Contains(got, "sb cloud setup") || !strings.Contains(got, "--reuse-unknown") {
		t.Fatal(got)
	}
	// Under the old hook a reused session stays unknown.
	second, argv := r.start(0, "--reuse-unknown")
	if !strings.Contains(argv, "<session_01>") {
		t.Fatal(argv)
	}
	r.want(0, "--json", "cloud", "poll", "--job", second.ID)
	if strings.Contains(r.out.String(), `"started"`) {
		t.Fatal(r.out.String())
	}

	// With the current hook a job is "not started" until it reports the prompt.
	r = newCloudRig(t)
	one, _ := r.start(0)
	two, _ := r.start(0)
	r.gh.set("replies/a.jsonl", hookLine2(one, 1, "UserPromptSubmit", nil))
	r.want(0, "cloud", "poll")
	started := func(id string) any {
		t.Helper()
		for _, row := range r.want(0, "--json", "cloud", "poll", "--job", id)["jobs"].([]any) {
			return row.(map[string]any)["started"]
		}
		return "missing"
	}
	if started(one.ID) != true || started(two.ID) != false {
		t.Fatal(r.out.String())
	}
	// The prompt record is not a reply, and does not finish the job.
	if j := r.job(one.ID); len(j.Replies) != 0 || j.State != "running" {
		t.Fatal(j)
	}
	r.want(0, "--json", "jobs")
	if !strings.Contains(r.out.String(), "not started") || !strings.Contains(r.out.String(), `"started":false`) {
		t.Fatal(r.out.String())
	}
}

func TestCloudRoles(t *testing.T) {
	r := newCloudRig(t)
	build, _ := r.start(0)
	r.answer(build, pushed)
	// A review never goes into a build session, free as it is.
	review, argv := r.start(0, "--role", "Review")
	if strings.Contains(argv, "<-p>") || review.Role != "review" {
		t.Fatal(argv, review)
	}
	r.pool("1 build session_01 free", "2 review session_02 busy")
	r.answer(review, pushed)
	again, argv := r.start(0, "--role", "review")
	if argv != followUp(again, "session_02") {
		t.Fatal(argv)
	}
	if _, argv := r.start(0); !strings.Contains(argv, "<session_01>") {
		t.Fatal(argv)
	}
	r.answer(again, pushed)
	// The pool counts all roles: with no free test session, no room and no free
	// session to spare, full.
	third, _ := r.start(0)
	r.start(4, "--role", "test")
	if got := r.diag.String(); !strings.Contains(got, "no test session") || !strings.Contains(got, "--new-session replaces") {
		t.Fatal(got)
	}
	// A fresh session replaces one that is not in use, its own role first.
	r.pool("1 build session_01 busy", "2 review session_02 free", "3 build session_03 busy")
	fresh, argv := r.start(0, "--role", "test", "--new-session")
	if strings.Contains(argv, "<-p>") || fresh.SessionID != "session_04" {
		t.Fatal(argv)
	}
	r.pool("1 build session_01 busy", "2 test session_04 busy", "3 build session_03 busy")
	// All in use: --new-session is refused too.
	if _, argv := r.start(4, "--new-session"); argv != "" {
		t.Fatal(argv, third)
	}
	r.want(2, "cloud", "claude", "--cwd", r.repo, "--prompt", "x", "--role", " ")
}

// --new-session never pushes out unpushed work, and a failed one keeps the old
// session.
func TestCloudNewSessionReplaces(t *testing.T) {
	r := newCloudRig(t)
	r.config("[cloud]\npool_size=1\n")
	first, _ := r.start(0)
	r.answer(first, with("pushed", false))
	r.start(4, "--new-session")
	r.answer(first, pushed)
	r.flag("exit1", true)
	r.start(1, "--new-session")
	r.pool("1 build session_01 free")
	r.flag("exit1", false)
	r.start(0, "--new-session")
	r.pool("1 build session_02 busy")
}

func TestCloudAccountLimit(t *testing.T) {
	r := newCloudRig(t)
	r.config("[cloud]\npool_size=10\naccount_limit=2\nquiet_after='1h'\n")
	first, _ := r.start(0)
	second, _ := r.start(0)
	if _, argv := r.start(4); argv != "" || !strings.Contains(r.diag.String(), "account_limit = 2") {
		t.Fatal(argv, r.diag.String())
	}
	r.want(0, "cloud", "claude", "personal", "--cwd", r.repo, "--prompt", "task")

	// A job quiet past the threshold no longer counts, but keeps its session.
	r.age(first.ID, 2*time.Hour)
	third, _ := r.start(0)
	if third.SessionID == first.SessionID {
		t.Fatal(third)
	}
	r.start(4)
	r.want(0, "--json", "cloud", "poll")
	if !strings.Contains(r.out.String(), `"quiet":true`) || !strings.Contains(r.diag.String(), "no reply for a while from job "+first.ID) {
		t.Fatal(r.out.String(), r.diag.String())
	}
	r.want(0, "--json", "jobs")
	if !strings.Contains(r.out.String(), "no reply for a while") {
		t.Fatal(r.out.String())
	}
	r.want(0, "cloud", "session")
	if !strings.Contains(r.out.String(), "busy, no reply for a while (sb cloud close "+first.ID+")") {
		t.Fatal(r.out.String())
	}
	// A late answer makes it normal again.
	r.answer(first, pushed)
	r.want(0, "--json", "cloud", "poll", "--job", first.ID)
	if strings.Contains(r.out.String(), `"quiet"`) || r.job(first.ID).State != "ok" || second.ID == "" {
		t.Fatal(r.out.String())
	}
}

func TestCloudTicket(t *testing.T) {
	r := newCloudRig(t)
	first, _ := r.start(0, "--ticket", "APP-92")
	// Any account, any case: one build per ticket.
	for _, args := range [][]string{{"work"}, {"personal"}} {
		state := r.read(r.app.cloudPath())
		r.want(5, "cloud", "claude", args[0], "--cwd", r.repo, "--prompt", "x", "--ticket", "app-92")
		if got := r.diag.String(); !strings.Contains(got, first.ID) || !strings.Contains(got, first.SessionURL) || r.read(r.app.cloudPath()) != state {
			t.Fatal(got)
		}
	}
	if _, argv := r.start(5, "--ticket", "APP-92", "--wait-slot", "1h"); argv != "" {
		t.Fatal(argv)
	}
	// A review and a test run of it can be open beside the build.
	r.start(0, "--ticket", "APP-92", "--role", "review")
	r.start(0, "--ticket", "APP-92", "--role", "test")
	for _, args := range [][]string{
		{"--ticket", ""},
		{"--take-over", "x"},
		{"--ticket", "APP-1", "--take-over", " "},
	} {
		r.start(2, args...)
	}
	// A finished one does not block.
	r.answer(first, pushed)
	second, _ := r.start(0, "--ticket", "APP-92")

	// --take-over closes the holder, and records why on both.
	r.config("[cloud]\npool_size=5\n")
	third, _ := r.start(0, "--ticket", "APP-92", "--take-over", "frozen since 15:00")
	old := r.job(second.ID)
	if old.ClosedAt == nil || old.TakenOverBy != third.ID || !strings.Contains(old.CloseReason, "frozen since 15:00") || !slices.Equal(third.TookOver, []string{second.ID}) || third.TakeOverReason != "frozen since 15:00" {
		t.Fatalf("%+v %+v", old, third)
	}
	if got := r.diag.String(); !strings.Contains(got, "may still be running and could still push") || third.SessionID == second.SessionID {
		t.Fatal(got, third)
	}
	// The closed job's session is retired, and it no longer blocks.
	if s := r.store(); slices.ContainsFunc(s.ListShared("", "", 0), func(v cloud.SharedSession) bool { return v.SessionID == second.SessionID }) {
		t.Fatal(s.Sessions)
	}
	r.want(0, "cloud", "close", third.ID)
	r.start(0, "--ticket", "APP-92")
}

func TestCloudClose(t *testing.T) {
	r := newCloudRig(t)
	r.config("[cloud]\npool_size=1\n")
	job, _ := r.start(0)
	r.start(4)
	state := r.read(r.app.cloudPath())
	r.want(0, "--dry-run", "cloud", "close", job.ID)
	if !strings.Contains(r.out.String(), "would_close") || r.read(r.app.cloudPath()) != state {
		t.Fatal(r.out.String())
	}
	doc := r.want(0, "--json", "cloud", "close", job.ID, "--reason", "stuck")
	if doc["note"] != cloudCloseNote || len(doc["retired"].([]any)) != 1 {
		t.Fatal(r.out.String())
	}
	closed := r.job(job.ID)
	if closed.ClosedAt == nil || closed.CloseReason != "stuck" || closed.State != "running" {
		t.Fatal(closed)
	}
	r.pool()
	r.want(0, "--json", "jobs")
	if !strings.Contains(r.out.String(), `"closed_at"`) || !strings.Contains(r.out.String(), `"state":"running"`) {
		t.Fatal(r.out.String())
	}
	r.want(2, "cloud", "close", job.ID)
	r.want(2, "cloud", "send", job.ID, "--prompt", "x")
	next, argv := r.start(0)
	if strings.Contains(argv, "<-p>") {
		t.Fatal("reused a closed job's session", argv)
	}
	r.answer(next, pushed)
	r.want(2, "cloud", "close", next.ID)
	// A late answer to the closed job does not bring its session back.
	r.gh.set("replies/late.jsonl", hookLine2(job, 1, "Stop", pushed))
	r.want(0, "cloud", "poll")
	r.pool("1 build session_02 free")
}

// send keeps to its own session, but not beside another unfinished job, nor past
// a limit.
func TestCloudSendLimits(t *testing.T) {
	r := newCloudRig(t)
	first, _ := r.start(0, "--ticket", "APP-1")
	r.want(0, "cloud", "send", first.ID, "--prompt", "more")
	r.answer(first, pushed)
	second, _ := r.start(0)
	calls := r.read(filepath.Join(r.home, "calls"))
	r.want(4, "cloud", "send", first.ID, "--prompt", "x")
	if r.run("--dry-run", "cloud", "send", first.ID, "--prompt", "x") != 4 || !strings.Contains(r.diag.String(), second.ID) || r.read(filepath.Join(r.home, "calls")) != calls {
		t.Fatal(r.diag.String())
	}
	r.answer(second, pushed)
	// Reopening a finished job counts against the limits.
	r.config("[cloud]\naccount_limit=1\n")
	other, _ := r.start(0, "--role", "review")
	r.want(4, "cloud", "send", first.ID, "--prompt", "x")
	r.config("")
	r.answer(other, pushed)
	r.start(0, "--ticket", "APP-1", "--new-session")
	r.want(5, "cloud", "send", first.ID, "--prompt", "x")
}

func TestCloudWaitSlot(t *testing.T) {
	r := newCloudRig(t)
	r.config("[cloud]\npool_size=1\n")
	first, _ := r.start(0)
	sleeps := 0
	r.app.cloudSleep = func(context.Context, time.Duration) bool {
		sleeps++
		// Nothing is locked while waiting: this would block for ever.
		if err := cloud.Update(r.app.cloudPath(), func(*cloud.Store) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if sleeps == 2 {
			r.gh.set("replies/a.jsonl", hookLine2(first, 1, "Stop", pushed))
		}
		return sleeps < 10
	}
	second, argv := r.start(0, "--wait-slot", "30m")
	if sleeps != 2 || argv != followUp(second, "session_01") {
		t.Fatal(sleeps, argv)
	}
	// Time runs out.
	sleeps = 5
	if _, argv := r.start(4, "--wait-slot", "30m"); argv != "" || sleeps != 10 {
		t.Fatal(sleeps, argv)
	}
	// Waiting cannot help when no job holds the slot.
	r.answer(second, with("pushed", false))
	sleeps = 0
	r.start(4, "--wait-slot", "30m")
	if sleeps != 0 {
		t.Fatal(sleeps)
	}
	r.start(2, "--wait-slot", "25h")
}

// A new session whose creation is uncertain keeps the job and the ticket, and
// no second one is started; a certain failure keeps nothing.
func TestCloudCreateOutcomes(t *testing.T) {
	for _, mode := range []string{"stuck", "unreported"} {
		r := newCloudRig(t)
		r.flag(mode, true)
		if mode == "stuck" {
			r.app.cloudTimeout = time.Second
		}
		job, _ := r.start(1, "--ticket", "APP-2")
		if job.ID == "" || job.Launch != "" || job.Turn != 0 || job.Summary != "delivery of turn 1 unconfirmed" || !strings.Contains(r.diag.String(), "sb cloud close "+job.ID) {
			t.Fatal(mode, job, r.diag.String())
		}
		r.pool()
		r.flag(mode, false)
		if _, argv := r.start(5, "--ticket", "APP-2"); argv != "" {
			t.Fatal(mode, argv)
		}
		r.want(2, "cloud", "send", job.ID, "--prompt", "x")
		r.answer(job, pushed)
		r.start(0, "--ticket", "APP-2")
	}
	r := newCloudRig(t)
	r.flag("exit1", true)
	r.start(1, "--ticket", "APP-2")
	if s := r.store(); len(s.Jobs) != 0 || len(s.Sessions) != 0 {
		t.Fatal(s.Jobs, s.Sessions)
	}
}

// A clear failure of a pooled session falls back to one new one in its slot.
func TestCloudSessionFallback(t *testing.T) {
	for _, mode := range []string{"fail", "refuse"} {
		r := newCloudRig(t)
		first, _ := r.start(0)
		r.answer(first, pushed)
		r.flag(mode, true)
		job, argv := r.start(0)
		if strings.Count(argv, "<-p>") != 1 || strings.Count(argv, "<--name>") != 1 || !strings.HasPrefix(argv, followUp(job, "session_01")) || !strings.Contains(argv, "<sb: o/r 1>") {
			t.Fatalf("%s argv %q", mode, argv)
		}
		if job.SessionID != "session_02" || job.Turn != 1 || job.Reused || len(r.store().Jobs) != 2 || strings.Contains(r.diag.String(), "private-failure") {
			t.Fatal(mode, job, r.diag.String())
		}
		r.pool("1 build session_02 busy")
		// When the new session fails too, the stored one is kept.
		r.answer(job, pushed)
		r.write(filepath.Join(r.bin, "claude"), "#!/bin/sh\necho \"$1\" >> \"$HOME/tries\"\nexit 1\n")
		r.start(1)
		if got := r.read(filepath.Join(r.home, "tries")); got != "-p\n--name\n" || len(r.store().Jobs) != 2 {
			t.Fatal(mode, got)
		}
		r.pool("1 build session_02 free")
	}
}

// When the message may have arrived, no second session is started.
func TestCloudSessionNoFallbackWhenUnknown(t *testing.T) {
	for _, mode := range []string{"hang", "garbled", "killed"} {
		r := newCloudRig(t)
		first, _ := r.start(0)
		r.answer(first, pushed)
		r.flag(mode, true)
		if mode == "hang" {
			r.app.cloudTimeout = 300 * time.Millisecond
		}
		job, argv := r.start(1)
		if strings.Contains(argv, "<--name>") || argv != followUp(job, "session_01") {
			t.Fatalf("%s argv %q", mode, argv)
		}
		if job.State != "running" || job.Turn != 0 || job.NextTurn != 2 || job.Summary != "delivery of turn 1 unconfirmed" {
			t.Fatal(mode, job)
		}
		if got := r.diag.String(); !strings.Contains(got, "no new session was started") || !strings.Contains(got, job.ID) || strings.Contains(got, "private-failure") {
			t.Fatal(mode, got)
		}
		r.pool("1 build session_01 busy")
		// A reply that does arrive still finds the job.
		r.answer(job, pushed)
		if got := r.job(job.ID); got.State != "ok" || got.Turn != 1 {
			t.Fatal(mode, got)
		}
		r.pool("1 build session_01 free")
	}
}

// An unknown follow-up keeps the session busy; a refused one does not.
func TestCloudSendUnknown(t *testing.T) {
	r := newCloudRig(t)
	first, _ := r.start(0)
	r.answer(first, pushed)
	r.flag("refuse", true)
	r.want(1, "cloud", "send", first.ID, "--prompt", "x")
	r.pool("1 build session_01 free")
	r.flag("refuse", false)
	r.flag("garbled", true)
	r.want(1, "cloud", "send", first.ID, "--prompt", "x")
	r.pool("1 build session_01 busy")
}

func TestCloudSessionListAndReset(t *testing.T) {
	r := newCloudRig(t)
	if doc := r.want(0, "--json", "cloud", "session"); len(doc["sessions"].([]any)) != 0 {
		t.Fatal(r.out.String())
	}
	job, _ := r.start(0, "--ticket", "APP-3")
	r.want(0, "cloud", "claude", "personal", "--cwd", r.repo, "--prompt", "task")
	if err := cloud.Update(r.app.cloudPath(), func(s *cloud.Store) error {
		s.Sessions = append(s.Sessions, cloud.SharedSession{Repo: "o/other", Account: "claude/work", Slot: 1, Role: "build", SessionID: "session_09", LastUsed: time.Now().Add(-100 * time.Hour)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	count := func(key string, args ...string) int {
		t.Helper()
		return len(r.want(0, append([]string{"--json", "cloud", "session"}, args...)...)[key].([]any))
	}
	if count("sessions") != 3 || count("sessions", "--repo", "O/R") != 2 || count("sessions", "--cwd", r.repo) != 2 || count("sessions", "--account", "claude/work") != 2 || count("sessions", "--slot", "2") != 0 {
		t.Fatal(r.out.String())
	}
	one := r.want(0, "--json", "cloud", "session", "--repo", "o/r", "--account", "claude/work")["sessions"].([]any)[0].(map[string]any)
	if one["slot"] != 1.0 || one["role"] != "build" || one["state"] != "busy" || one["ticket"] != "APP-3" || one["job_id"] != job.ID || one["session_url"] != "https://claude.ai/code/session_01" || one["idle"] != false || one["jobs_sent"] != 1.0 {
		t.Fatal(one)
	}
	r.want(0, "cloud", "session")
	got := r.out.String()
	if !strings.Contains(got, "o/r\tclaude/work\tsession_01\thttps://claude.ai/code/session_01\tjobs 1\t") || !strings.Contains(got, "\tslot 1\tbuild\tbusy\tticket APP-3\n") ||
		!strings.Contains(got, "work state unknown\tticket -\tidle\n") || !strings.Contains(got, "does not prove the work was pushed") {
		t.Fatal(got)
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
	r.want(0, "cloud", "session", "--reset", "--repo", "o/r", "--account", "claude/work", "--slot", "1")
	if !strings.Contains(r.out.String(), "forgot\to/r\tclaude/work\t") || !strings.Contains(r.out.String(), "archive in the Claude app") {
		t.Fatal(r.out.String())
	}
	s := r.store()
	if left := s.ListShared("", "", 0); len(left) != 2 || s.Find(job.ID) == nil {
		t.Fatal(left)
	}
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
	r.pool("1 build session_01 busy")
	t.Chdir(r.repo)
	r.want(0, "cloud", "session", "--reset")
	r.pool()
}

func TestCloudSessionAmbiguousID(t *testing.T) {
	r := newCloudRig(t)
	first, _ := r.start(0)
	r.answer(first, pushed)
	second, _ := r.start(0)
	calls := r.read(filepath.Join(r.home, "calls"))
	for _, args := range [][]string{
		{"cloud", "send", "session_01", "--prompt", "x"},
		{"cloud", "poll", "--job", "session_01"},
		{"cloud", "close", "session_01"},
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
	// Three jobs of one session, one after another; the last is unfinished.
	line := func(token string, turn int, msg, clock, work string) string {
		s := reply(token, turn, msg)
		s = s[:strings.Index(s, `"timestamp":"`)+len(`"timestamp":"1970-01-01T`)] + clock + s[strings.Index(s, `Z"`):]
		return strings.Replace(s, "}\n", work+"}\n", 1)
	}
	safe := `,"hook":2,"work":{"pushed":true}`
	prompt := func(job cloud.Job) string { return hookLine2(job, 1, "UserPromptSubmit", nil) }
	first, _ := r.start(0)
	r.want(0, "cloud", "send", first.ID, "--prompt", "two")
	a1, a2 := line(first.Token, 1, "a1", "00:16:30", ""), line(first.Token, 2, "a2", "00:16:35", safe)
	p1 := prompt(first)
	r.gh.set(path, started+p1+a1+a2)
	r.want(0, "cloud", "poll")
	second, _ := r.start(0)
	b1 := line(second.Token, 1, "b1", "00:16:40", safe)
	r.gh.set(path, started+p1+a1+a2+b1)
	r.want(0, "cloud", "poll")
	third, _ := r.start(0)
	r.want(0, "cloud", "send", third.ID, "--prompt", "two")
	p3 := prompt(third)
	c1 := line(third.Token, 1, "c1", "00:16:41", "")
	if first.SessionID != third.SessionID {
		t.Fatal("not one session", first, third)
	}
	r.gh.set(path, started+p1+a1+a2+b1+p3+c1)
	r.gh.set("README.md", "keep")
	r.want(0, "cloud", "poll")

	// The third job is unfinished: all of its lines stay. Finished prompts go.
	doc := r.want(0, "--json", "cloud", "clean", "--repo", "o/r")
	if got := cleaned(doc, "rewritten")[path]; !strings.Contains(got, "unfinished job "+third.ID) {
		t.Fatal(r.out.String())
	}
	if r.gh.files[path] != a2+b1+p3+c1 {
		t.Fatalf("%q", r.gh.files[path])
	}
	r.want(0, "cloud", "poll")
	for _, id := range []string{first.ID, second.ID} {
		if r.job(id).State != "ok" {
			t.Fatal(r.job(id))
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

// launchMany runs n launches at once and counts their exit codes.
func (r *cloudRig) launchMany(n int, extra ...string) map[int]int {
	r.t.Helper()
	// Each creation gets its own session id.
	r.write(filepath.Join(r.bin, "claude"), "#!/bin/sh\necho \"$1\" >> \"$HOME/tries\"\nprintf 'Created cloud session: t\\r\\nView: https://claude.ai/code/session_%s\\r\\n' $$\n")
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for range n {
		app := *r.app
		app.Out, app.Err = &bytes.Buffer{}, &bytes.Buffer{}
		wg.Go(func() {
			<-start
			code := app.Run(append([]string{"--no-log", "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "task"}, extra...))
			mu.Lock()
			defer mu.Unlock()
			codes[code]++
		})
	}
	close(start)
	wg.Wait()
	return codes
}

// The limits and the ticket hold when many launches run at once.
func TestCloudLaunchesAtOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		args   []string
		ok     int
		code   int
	}{
		"pool":    {"", nil, 3, 4},
		"account": {"[cloud]\npool_size=20\naccount_limit=4\n", nil, 4, 4},
		"ticket":  {"[cloud]\npool_size=20\n", []string{"--ticket", "APP-9"}, 1, 5},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCloudRig(t)
			r.config(tc.config)
			codes := r.launchMany(12, tc.args...)
			if codes[0] != tc.ok || codes[tc.code] != 12-tc.ok {
				t.Fatal(codes)
			}
			s := r.store()
			if len(s.Jobs) != tc.ok || len(s.Sessions) != tc.ok || strings.Count(r.read(filepath.Join(r.home, "tries")), "--name") != tc.ok {
				t.Fatal(len(s.Jobs), s.Sessions)
			}
			slots := map[int]bool{}
			for _, v := range s.Sessions {
				slots[v.Slot] = true
			}
			if left, _ := filepath.Glob(r.app.cloudPath() + ".launch-*"); len(slots) != tc.ok || len(left) != 0 {
				t.Fatal(s.Sessions, left)
			}
		})
	}
}

// A turn typed in the web app after the job finished can leave work behind: the
// next launch reads the newer report before reusing the session.
func TestCloudReportRefreshedBeforeReuse(t *testing.T) {
	r := newCloudRig(t)
	first, _ := r.start(0)
	r.answer(first, pushed)
	r.pool("1 build session_01 free")
	r.gh.set("replies/web.jsonl", hookLine2(first, 1, "Stop", with("uncommitted", 1)))
	if _, argv := r.start(0); strings.Contains(argv, "<-p>") {
		t.Fatal("reused", argv)
	}
	r.pool("1 build session_01 unpushed", "2 build session_02 busy")
}

// A session where a closed job may still run takes no follow-up either.
func TestCloudSendBesideClosedJob(t *testing.T) {
	r := newCloudRig(t)
	first, _ := r.start(0)
	r.answer(first, pushed)
	second, _ := r.start(0)
	r.want(0, "cloud", "close", second.ID)
	calls := r.read(filepath.Join(r.home, "calls"))
	r.want(2, "cloud", "send", first.ID, "--prompt", "x")
	if !strings.Contains(r.diag.String(), second.ID) || r.read(filepath.Join(r.home, "calls")) != calls {
		t.Fatal(r.diag.String())
	}
}

// threeBuilds fills the pool with build jobs, slot 1 first.
func threeBuilds(r *cloudRig) (jobs [3]cloud.Job) {
	r.t.Helper()
	for i := range jobs {
		jobs[i], _ = r.start(0)
	}
	return jobs
}

// A role with no session takes the longest unused free one of a role holding
// several.
func TestCloudRoleTakesSurplusSlot(t *testing.T) {
	r := newCloudRig(t)
	jobs := threeBuilds(r)
	for _, j := range jobs {
		r.answer(j, pushed)
	}
	// Slot 1 is used again, which leaves slot 2 the longest unused.
	r.want(0, "cloud", "send", jobs[0].ID, "--prompt", "more")
	r.answer(jobs[0], pushed)

	state := r.read(r.app.cloudPath())
	doc := r.want(0, "--json", "--dry-run", "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "task", "--role", "review")
	if doc["replaces"] != "session_02" || doc["slot"] != 2.0 || doc["session"] != "new" || r.read(r.app.cloudPath()) != state {
		t.Fatal(r.out.String())
	}
	// A failed creation keeps the old session.
	r.flag("exit1", true)
	r.start(1, "--role", "review")
	r.pool("1 build session_01 free", "2 build session_02 free", "3 build session_03 free")
	r.flag("exit1", false)
	review, argv := r.start(0, "--role", "review")
	if strings.Contains(argv, "<-p>") || !strings.Contains(argv, "<sb: o/r 2>") || !strings.Contains(r.diag.String(), "replacing the pooled session in slot 2, https://claude.ai/code/session_02") {
		t.Fatal(argv, r.diag.String())
	}
	r.pool("1 build session_01 free", "2 review "+review.SessionID+" busy", "3 build session_03 free")
	// It has a session now: a second review takes no other.
	if _, argv := r.start(4, "--role", "review"); argv != "" {
		t.Fatal(argv)
	}
}

// With every build busy a review waits for one to finish clean.
func TestCloudRoleWaitsForSurplusSlot(t *testing.T) {
	r := newCloudRig(t)
	jobs := threeBuilds(r)
	if _, argv := r.start(4, "--role", "review"); argv != "" {
		t.Fatal(argv)
	}
	sleeps := 0
	r.app.cloudSleep = func(context.Context, time.Duration) bool {
		sleeps++
		if sleeps == 2 {
			r.gh.set("replies/a.jsonl", hookLine2(jobs[1], 1, "Stop", pushed))
		}
		return sleeps < 10
	}
	review, argv := r.start(0, "--role", "review", "--wait-slot", "30m")
	if sleeps != 2 || !strings.Contains(argv, "<sb: o/r 2>") {
		t.Fatal(sleeps, argv)
	}
	r.pool("1 build session_01 busy", "2 review "+review.SessionID+" busy", "3 build session_03 busy")
}

// A role's only session is never taken, however long unused.
func TestCloudRoleKeepsOnlySession(t *testing.T) {
	r := newCloudRig(t)
	sleeps := 0
	r.app.cloudSleep = func(context.Context, time.Duration) bool { sleeps++; return false }
	test, _ := r.start(0, "--role", "test")
	deploy, _ := r.start(0, "--role", "deploy")
	build, _ := r.start(0)
	// Busy or free, one slot each leaves nothing to wait for or to take.
	for range 2 {
		if _, argv := r.start(4, "--role", "review", "--wait-slot", "30m"); argv != "" || sleeps != 0 {
			t.Fatal(argv, sleeps)
		}
		for _, want := range []string{"each other role holds one slot", "--new-session", "cloud.pool_size", "--reset --slot N"} {
			if !strings.Contains(r.diag.String(), want) {
				t.Fatal(r.diag.String())
			}
		}
		for _, j := range []cloud.Job{test, deploy, build} {
			if r.job(j.ID).State != "ok" {
				r.answer(j, pushed)
			}
		}
	}
	// The older test session stays; one of the two builds goes.
	r = newCloudRig(t)
	test, _ = r.start(0, "--role", "test")
	one, _ := r.start(0)
	two, _ := r.start(0)
	for _, j := range []cloud.Job{test, one, two} {
		r.answer(j, pushed)
	}
	review, _ := r.start(0, "--role", "review")
	r.pool("1 test session_01 free", "2 review "+review.SessionID+" busy", "3 build session_03 free")
}

// Unpushed and unknown sessions are never taken.
func TestCloudRoleTakesOnlyFreeSessions(t *testing.T) {
	r := newCloudRig(t)
	jobs := threeBuilds(r)
	r.answer(jobs[0], with("pushed", false))
	r.answer(jobs[1], nil)
	r.answer(jobs[2], pushed)
	review, _ := r.start(0, "--role", "review")
	r.pool("1 build session_01 unpushed", "2 build session_02 unknown", "3 review "+review.SessionID+" busy")

	r = newCloudRig(t)
	jobs = threeBuilds(r)
	r.answer(jobs[0], with("pushed", false))
	r.answer(jobs[1], nil)
	r.answer(jobs[2], with("uncommitted", 1))
	sleeps := 0
	r.app.cloudSleep = func(context.Context, time.Duration) bool { sleeps++; return false }
	if _, argv := r.start(4, "--role", "review", "--wait-slot", "30m"); argv != "" || sleeps != 0 {
		t.Fatal(argv, sleeps)
	}
}

// A role that has a session waits only for its own, not for a surplus one.
func TestCloudRoleWithSessionDoesNotWaitForOthers(t *testing.T) {
	r := newCloudRig(t)
	review, _ := r.start(0, "--role", "review")
	r.start(0)
	r.start(0)
	r.answer(review, with("pushed", false))
	sleeps := 0
	r.app.cloudSleep = func(context.Context, time.Duration) bool { sleeps++; return false }
	r.start(4, "--role", "review", "--wait-slot", "30m")
	if sleeps != 0 {
		t.Fatal(sleeps)
	}
}

func TestCloudReviewsAtOnceTakeOneSlot(t *testing.T) {
	r := newCloudRig(t)
	for _, j := range threeBuilds(r) {
		r.answer(j, pushed)
	}
	codes := r.launchMany(2, "--role", "review")
	if codes[0] != 1 || codes[4] != 1 {
		t.Fatal(codes)
	}
	s := r.store()
	roles := map[string]int{}
	for _, v := range s.ListShared("", "", 0) {
		roles[v.Role]++
	}
	if roles["build"] != 2 || roles["review"] != 1 {
		t.Fatal(s.Sessions)
	}
}
