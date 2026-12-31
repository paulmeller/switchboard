package cmd

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"switchboard/internal/cloud"
)

// hookLine is one line as the reply hook writes it; turn 0 is SessionStart.
func hookLine(token string, turn int, msg string) string {
	line := reply(token, turn, msg)
	if turn == 0 {
		line = strings.NewReplacer(`"Stop"`, `"SessionStart"`, `"turn":0`, `"turn":1`).Replace(line)
	}
	return line
}

// sessionRig has one finished job whose session file holds every turn.
func sessionRig(t *testing.T) (*cloudRig, cloud.Job) {
	t.Helper()
	r := newCloudRig(t)
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "one")
	job := r.job()
	r.want(0, "cloud", "send", job.ID, "--prompt", "two")
	r.gh.set("replies/hook-1.jsonl", hookLine(job.Token, 0, "started")+hookLine(job.Token, 1, "first")+hookLine(job.Token, 2, "second"))
	r.want(0, "cloud", "poll")
	r.gh.take()
	return r, r.job()
}

func TestCloudCleanRewrite(t *testing.T) {
	r, job := sessionRig(t)
	const path = "replies/hook-1.jsonl"
	before, state := r.gh.files[path], r.read(r.app.cloudPath())

	doc := r.want(0, "--json", "--dry-run", "cloud", "clean", "--repo", "o/r")
	if got := cleaned(doc, "rewritten"); doc["status"] != "would_remove" || len(cleaned(doc, "removed")) != 0 || !strings.Contains(got[path], "drops 2 older lines") {
		t.Fatal(r.out.String())
	}
	r.want(0, "--dry-run", "cloud", "clean", "--repo", "o/r")
	if !strings.Contains(r.out.String(), "would_rewrite\t"+path+"\t") {
		t.Fatal(r.out.String())
	}
	for _, call := range r.gh.take() {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatal("dry run wrote", call)
		}
	}
	if r.gh.files[path] != before || r.read(r.app.cloudPath()) != state {
		t.Fatal("dry run changed something")
	}

	tip := r.gh.rev
	doc = r.want(0, "--json", "cloud", "clean", "--repo", "o/r")
	if doc["status"] != "removed" || len(cleaned(doc, "rewritten")) != 1 || len(cleaned(doc, "removed")) != 0 {
		t.Fatal(r.out.String())
	}
	latest := hookLine(job.Token, 2, "second")
	if r.gh.files[path] != latest || len(r.gh.files) != 1 {
		t.Fatalf("%q", r.gh.files)
	}
	if !slices.Equal(r.gh.parents, []string{fmt.Sprintf("%040x", tip)}) || len(r.gh.patches) != 1 || !strings.Contains(r.gh.patches[0], `"force":false`) {
		t.Fatal(r.gh.parents, r.gh.patches)
	}
	if r.read(r.app.cloudPath()) != state {
		t.Fatal("clean changed local state")
	}

	// The changed blob is read again and nothing in it is new.
	r.gh.take()
	doc = r.want(0, "--json", "cloud", "poll")
	repo := doc["repos"].([]any)[0].(map[string]any)
	if repo["status"] != "updated" || repo["new_replies"] != float64(0) || !slices.ContainsFunc(r.gh.take(), func(c string) bool { return strings.HasPrefix(c, "GET git/blobs/") }) {
		t.Fatal(r.out.String())
	}
	if after := r.job(); after.State != "ok" || after.Turn != 2 || after.RepliedTurn != 2 || after.UpdatedAt != job.UpdatedAt || !slices.Equal(after.Replies, job.Replies) {
		t.Fatalf("%+v", after)
	}
	if doc := r.want(0, "--json", "cloud", "clean", "--repo", "o/r"); doc["status"] != "nothing_to_remove" || !strings.Contains(cleaned(doc, "kept")[path], "only the latest reply") {
		t.Fatal(r.out.String())
	}

	// The hook appends the next turn to the rewritten file.
	r.want(0, "cloud", "send", job.ID, "--prompt", "three")
	r.gh.set(path, r.gh.files[path]+hookLine(job.Token, 3, "third"))
	r.want(0, "cloud", "poll")
	if after := r.job(); after.State != "ok" || after.RepliedTurn != 3 || len(after.Replies) != len(job.Replies)+1 {
		t.Fatalf("%+v", after)
	}
	r.want(0, "cloud", "clean", "--repo", "o/r")
	if r.gh.files[path] != hookLine(job.Token, 3, "third") {
		t.Fatalf("%q", r.gh.files[path])
	}
}

// One commit both rewrites and deletes, and a moved branch is planned again.
func TestCloudCleanRewriteAndDelete(t *testing.T) {
	r, job := sessionRig(t)
	r.gh.set("replies/old.jsonl", hookLine(job.Token, 1, "first"))
	moves := 0
	r.gh.onPatch = func() {
		if moves++; moves == 1 {
			r.gh.files["replies/hook-1.jsonl"] += hookLine("sbcloud-0000000000000000", 1, "pushed meanwhile")
			r.gh.rev++
		}
	}
	// The appended line makes the session file mixed, so it is left alone.
	doc := r.want(0, "--json", "cloud", "clean", "--repo", "o/r")
	if len(cleaned(doc, "rewritten")) != 0 || len(cleaned(doc, "removed")) != 1 || !strings.Contains(r.gh.files["replies/hook-1.jsonl"], "pushed meanwhile") {
		t.Fatal(r.out.String())
	}

	r, job = sessionRig(t)
	r.gh.set("replies/old.jsonl", hookLine(job.Token, 1, "first"))
	doc = r.want(0, "--json", "cloud", "clean", "--repo", "o/r")
	if len(cleaned(doc, "rewritten")) != 1 || len(cleaned(doc, "removed")) != 1 || len(r.gh.patches) != 1 || len(r.gh.files) != 1 || r.gh.files["replies/hook-1.jsonl"] != hookLine(job.Token, 2, "second") {
		t.Fatal(r.out.String(), r.gh.files)
	}
}

// A session file of an unfinished job, or with an unread line, is not rewritten.
func TestCloudCleanRewriteRefusals(t *testing.T) {
	r, job := sessionRig(t)
	const path = "replies/hook-1.jsonl"
	full := r.gh.files[path]
	check := func(why string) {
		t.Helper()
		doc := r.want(0, "--json", "cloud", "clean", "--repo", "o/r")
		if doc["status"] != "nothing_to_remove" || !strings.Contains(cleaned(doc, "kept")[path], why) || len(r.gh.patches) != 0 {
			t.Fatal(r.out.String())
		}
	}
	r.gh.set(path, full+hookLine(job.Token, 2, "not polled"))
	check("not stored locally")
	r.gh.set(path, full+"not json\n")
	check("does not recognise")
	r.gh.set(path, full)
	// A send whose outcome is unknown reserves a turn.
	if err := cloud.Update(r.app.cloudPath(), func(s *cloud.Store) error {
		s.Find(job.ID).NextTurn++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check("is not finished")
}

// cleanRig has a finished job with a superseded and a latest reply file, an
// unfinished job, and files clean must not judge as its own.
func cleanRig(t *testing.T) (*cloudRig, cloud.Job) {
	t.Helper()
	r := newCloudRig(t)
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "one")
	done := r.job()
	r.want(0, "cloud", "send", done.ID, "--prompt", "two")
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "other")
	var running cloud.Job
	s, err := cloud.Load(r.app.cloudPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range s.Jobs {
		if j.ID != done.ID {
			running = j
		}
	}
	r.gh.set("replies/old.jsonl", reply(done.Token, 1, "first"))
	r.gh.set("replies/hook-1.jsonl", reply(done.Token, 2, "second"))
	r.gh.set("replies/running.jsonl", reply(running.Token, 1, "working"))
	r.gh.set("replies/stranger.jsonl", reply("sbcloud-0000000000000000", 1, "not ours"))
	r.gh.set("replies/mixed.jsonl", reply(done.Token, 1, "first")+reply("sbcloud-0000000000000000", 1, "not ours"))
	r.gh.set("replies/junk.jsonl", reply(done.Token, 1, "first")+"not json\n")
	r.gh.set("README.md", "keep")
	r.want(0, "cloud", "poll")
	// The second job has a later turn still unanswered.
	if err := cloud.Update(r.app.cloudPath(), func(s *cloud.Store) error {
		j := s.Find(running.ID)
		j.Turn, j.NextTurn = 2, 3
		j.Refresh()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Written after the poll, so not stored locally.
	r.gh.set("replies/unread.jsonl", reply(done.Token, 1, "never polled"))
	r.gh.take()
	return r, done
}

func cleaned(doc map[string]any, key string) map[string]string {
	out := map[string]string{}
	for _, v := range doc[key].([]any) {
		f := v.(map[string]any)
		out[f["path"].(string)] = f["reason"].(string)
	}
	return out
}

func TestCloudCleanDryRun(t *testing.T) {
	r, _ := cleanRig(t)
	state := r.read(r.app.cloudPath())
	doc := r.want(0, "--json", "--dry-run", "cloud", "clean", "--cwd", r.repo)
	if got := slices.Collect(maps.Keys(cleaned(doc, "removed"))); doc["status"] != "would_remove" || !slices.Equal(got, []string{"replies/old.jsonl"}) || !strings.Contains(doc["note"].(string), "not archived or deleted") {
		t.Fatal(r.out.String())
	}
	for _, call := range r.gh.take() {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatal("dry run wrote", call)
		}
	}
	if len(cleaned(doc, "rewritten")) != 0 || len(r.gh.files) != 8 || r.read(r.app.cloudPath()) != state {
		t.Fatal("dry run changed something")
	}
	r.want(0, "--dry-run", "cloud", "clean", "--repo", "o/r")
	for _, want := range []string{"would_remove\treplies/old.jsonl\t", "kept\treplies/hook-1.jsonl\tholds only the latest reply", "by hand in the Claude app"} {
		if !strings.Contains(r.out.String(), want) {
			t.Error(want, r.out.String())
		}
	}
}

func TestCloudClean(t *testing.T) {
	r, done := cleanRig(t)
	state := r.read(r.app.cloudPath())
	tip := r.gh.rev
	doc := r.want(0, "--json", "cloud", "clean", "--cwd", r.repo)
	kept := cleaned(doc, "kept")
	for path, why := range map[string]string{
		"README.md":              "not a reply file",
		"replies/hook-1.jsonl":   "latest reply of job " + done.ID,
		"replies/running.jsonl":  "is not finished",
		"replies/stranger.jsonl": "not only from local",
		"replies/mixed.jsonl":    "not only from local",
		"replies/junk.jsonl":     "does not recognise",
		"replies/unread.jsonl":   "not stored locally",
	} {
		if !strings.Contains(kept[path], why) {
			t.Error(path, kept[path])
		}
	}
	if doc["status"] != "removed" || len(kept) != 7 || r.gh.files["replies/old.jsonl"] != "" || len(r.gh.files) != 7 {
		t.Fatal(r.out.String())
	}
	// One commit on the old tip, and a ref update that is never forced.
	if !slices.Equal(r.gh.parents, []string{fmt.Sprintf("%040x", tip)}) || len(r.gh.patches) != 1 || !strings.Contains(r.gh.patches[0], `"force":false`) {
		t.Fatal(r.gh.parents, r.gh.patches)
	}
	for _, call := range r.gh.take() {
		if !strings.HasPrefix(call, "GET ") && call != "POST git/trees" && call != "POST git/commits" && call != "PATCH git/refs/heads/replies" {
			t.Fatal("unexpected write", call)
		}
	}
	if r.read(r.app.cloudPath()) != state {
		t.Fatal("clean changed local state")
	}
	if doc := r.want(0, "--json", "cloud", "clean", "--cwd", r.repo); doc["status"] != "nothing_to_remove" || len(r.gh.patches) != 1 {
		t.Fatal(r.out.String())
	}
	// The next poll still works.
	r.want(0, "cloud", "poll")
}

func TestCloudCleanBranchMoved(t *testing.T) {
	r, _ := cleanRig(t)
	moves := 0
	// onPatch runs under the fake's lock.
	r.gh.onPatch = func() {
		if moves++; moves == 1 {
			r.gh.files["replies/new.jsonl"] = reply("sbcloud-0000000000000000", 1, "pushed meanwhile")
			r.gh.rev++
		}
	}
	doc := r.want(0, "--json", "cloud", "clean", "--cwd", r.repo)
	if len(r.gh.patches) != 2 || doc["status"] != "removed" || r.gh.files["replies/new.jsonl"] == "" || r.gh.files["replies/old.jsonl"] != "" {
		t.Fatal(r.gh.patches, r.out.String())
	}

	r, _ = cleanRig(t)
	r.gh.onPatch = func() { r.gh.rev++ }
	r.want(1, "cloud", "clean", "--cwd", r.repo)
	if len(r.gh.patches) != 3 || r.gh.files["replies/old.jsonl"] == "" || !strings.Contains(r.diag.String(), "nothing was removed") {
		t.Fatal(r.gh.patches, r.diag.String())
	}
	for _, body := range r.gh.patches {
		if !strings.Contains(body, `"force":false`) {
			t.Fatal("forced", body)
		}
	}
}

func TestCloudCleanRefusals(t *testing.T) {
	r := newCloudRig(t)
	r.want(2, "cloud", "clean", "--repo", "bad")
	r.want(2, "cloud", "clean", "--cwd", r.repo, "--repo", "o/x")
	r.want(2, "cloud", "clean", "--cwd", filepath.Join(r.repo, "missing"))
	r.want(2, "--stop-at", "50", "cloud", "clean", "--repo", "o/r")
	if doc := r.want(0, "--json", "cloud", "clean", "--repo", "o/r"); doc["status"] != "no_branch" {
		t.Fatal(r.out.String())
	}
	// A branch holding only superseded files is not emptied.
	r.want(0, "cloud", "claude", "work", "--cwd", r.repo, "--prompt", "one")
	job := r.job()
	r.gh.set("replies/old.jsonl", reply(job.Token, 1, "first"))
	r.want(0, "cloud", "poll")
	r.want(0, "cloud", "send", job.ID, "--prompt", "two")
	r.gh.set("replies/hook-1.jsonl", reply(job.Token, 2, "second"))
	r.want(0, "cloud", "poll")
	delete(r.gh.files, "replies/hook-1.jsonl")
	r.gh.rev++
	if doc := r.want(0, "--json", "cloud", "clean", "--repo", "o/r"); doc["status"] != "nothing_to_remove" || len(r.gh.patches) != 0 {
		t.Fatal(r.out.String())
	}
}

func TestSessionName(t *testing.T) {
	for prompt, want := range map[string]string{
		"fix it":                   "sb: fix it",
		"\n  \r\n\t fix it \nmore": "sb: fix it",
		"-x\x1b[1m":                "sb: -x [1m",
		"a [sb-cloud-job:sbcloud-0123456789abcdef turn:1] b": "sb: a  b",
		"sbcloud-0123456789abcdef":                           "sb: r",
		"\x07":                                               "sb: r",
		strings.Repeat("é", 300):                             "sb: " + strings.Repeat("é", 196),
	} {
		if got := sessionName(prompt, "o/r"); got != want {
			t.Errorf("%q: %q, want %q", prompt, got, want)
		}
	}
}
