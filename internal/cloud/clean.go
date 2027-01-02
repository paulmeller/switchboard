package cloud

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"switchboard/internal/jobs"
)

const (
	// maxCleanBlobs bounds the reply files examined; the rest are kept.
	maxCleanBlobs = 500
	// cleanAttempts bounds the retries when the branch moves under clean.
	cleanAttempts = 3
)

// errBranchMoved is a ref update GitHub refused as not a fast-forward.
var errBranchMoved = errors.New("the replies branch kept moving or refused the update; nothing was removed, try again")

// CleanFile is one file of the replies branch and why it is removed, rewritten
// or kept.
type CleanFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// CleanResult is the outcome of cleaning one repository's replies branch.
type CleanResult struct {
	Repo string `json:"repo"`
	// Status is removed, would_remove, nothing_to_remove or no_branch. Removed
	// covers deleted files and lines dropped from rewritten ones.
	Status string `json:"status"`
	DryRun bool   `json:"dry_run"`
	// Removed lists deleted files; Rewritten those cut to the lines still needed.
	Removed   []CleanFile `json:"removed"`
	Rewritten []CleanFile `json:"rewritten"`
	Kept      []CleanFile `json:"kept"`
	// Commit is the new tip of the branch, when one was pushed.
	Commit string `json:"commit,omitempty"`
}

type treeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

// Clean removes reply files, and older reply lines, that no job in the store at
// path still needs, as one commit on top of the replies branch. It never forces the ref and never writes
// local state. With dryRun it only reads.
func Clean(ctx context.Context, gh GitHub, path, repo string, dryRun bool) (CleanResult, error) {
	for attempt := 1; ; attempt++ {
		result, err := clean(ctx, gh, path, repo, dryRun)
		if !errors.Is(err, errBranchMoved) || attempt == cleanAttempts {
			return result, err
		}
	}
}

func clean(ctx context.Context, gh GitHub, path, repo string, dryRun bool) (CleanResult, error) {
	result := CleanResult{Repo: repo, Status: "nothing_to_remove", DryRun: dryRun, Removed: []CleanFile{}, Rewritten: []CleanFile{}, Kept: []CleanFile{}}
	base := "/repos/" + repo + "/git/"
	resp, err := gh.Do(ctx, "GET", base+"ref/heads/replies", "", nil)
	if err != nil {
		return result, err
	}
	switch resp.Status {
	case 404:
		result.Status = "no_branch"
		return result, nil
	case 200:
	default:
		return result, statusError(resp.Status)
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if json.Unmarshal(resp.Body, &ref) != nil || ref.Ref != repliesRef || !objectSHA.MatchString(ref.Object.SHA) {
		return result, errors.New("unexpected GitHub ref response")
	}
	tip := ref.Object.SHA
	var commit struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := getJSON(ctx, gh, base+"commits/"+tip, &commit); err != nil {
		return result, err
	}
	if !objectSHA.MatchString(commit.Tree.SHA) {
		return result, errors.New("unexpected GitHub commit response")
	}
	var tree struct {
		Truncated bool        `json:"truncated"`
		Tree      []treeEntry `json:"tree"`
	}
	if err := getJSON(ctx, gh, base+"trees/"+commit.Tree.SHA+"?recursive=1", &tree); err != nil {
		return result, err
	}
	if tree.Truncated {
		return result, errors.New("replies branch is too large for GitHub to list; delete old files from it")
	}
	// Read the store after the tip, so it is no older than what is judged.
	store, err := Load(path)
	if err != nil {
		return result, err
	}

	files, examined := 0, 0
	// content holds the new text of each rewritten file.
	content := map[string]string{}
	for _, entry := range tree.Tree {
		if entry.Type == "tree" {
			continue
		}
		files++
		keep := func(reason string) { result.Kept = append(result.Kept, CleanFile{entry.Path, reason}) }
		switch {
		case entry.Type != "blob" || !replyPath.MatchString(entry.Path) || !objectSHA.MatchString(entry.SHA):
			keep("not a reply file")
			continue
		case entry.Size > maxReplyFile:
			keep("too large to read")
			continue
		case examined == maxCleanBlobs:
			keep("not examined: too many reply files")
			continue
		}
		examined++
		data, err := readBlob(ctx, gh, base+"blobs/"+entry.SHA)
		if errors.Is(err, errTooLarge) {
			keep("too large to read")
			continue
		} else if err != nil {
			return result, err
		}
		switch v := judge(&store, repo, data); v.action {
		case deleteFile:
			result.Removed = append(result.Removed, CleanFile{entry.Path, v.reason})
		case rewriteFile:
			result.Rewritten = append(result.Rewritten, CleanFile{entry.Path, v.reason})
			content[entry.Path] = v.content
		default:
			keep(v.reason)
		}
	}
	// GitHub does not take a commit with an empty tree through this API.
	if n := len(result.Removed); n > 0 && n == files {
		result.Kept = append(result.Kept, CleanFile{result.Removed[n-1].Path, "removing it would leave the branch empty"})
		result.Removed = result.Removed[:n-1]
	}
	if len(result.Removed)+len(result.Rewritten) == 0 {
		return result, nil
	}
	if dryRun {
		result.Status = "would_remove"
		return result, nil
	}

	var entries []map[string]any
	for _, f := range result.Removed {
		// A null sha deletes the path from base_tree.
		entries = append(entries, map[string]any{"path": f.Path, "mode": "100644", "type": "blob", "sha": nil})
	}
	for _, f := range result.Rewritten {
		entries = append(entries, map[string]any{"path": f.Path, "mode": "100644", "type": "blob", "content": content[f.Path]})
	}
	newTree, err := createObject(ctx, gh, base+"trees", map[string]any{"base_tree": commit.Tree.SHA, "tree": entries})
	if err != nil {
		return result, err
	}
	next, err := createObject(ctx, gh, base+"commits", map[string]any{"message": fmt.Sprintf("sb-cloud: clean reply files (%d deleted, %d rewritten)", len(result.Removed), len(result.Rewritten)), "tree": newTree, "parents": []string{tip}})
	if err != nil {
		return result, err
	}
	body, err := json.Marshal(map[string]any{"sha": next, "force": false})
	if err != nil {
		return result, errors.New("cannot build the ref update")
	}
	resp, err = gh.Do(ctx, "PATCH", base+"refs/heads/replies", "", body)
	switch {
	case err != nil:
		return result, fmt.Errorf("%w; the branch may or may not have been updated, check with --dry-run", err)
	case resp.Status == 409 || resp.Status == 422:
		return result, errBranchMoved
	case resp.Status != 200:
		return result, statusError(resp.Status)
	}
	result.Status, result.Commit = "removed", next
	return result, nil
}

// createObject posts a git object and returns its sha.
func createObject(ctx context.Context, gh GitHub, path string, v any) (string, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return "", errors.New("cannot build the GitHub request")
	}
	resp, err := gh.Do(ctx, "POST", path, "", body)
	if err != nil {
		return "", err
	}
	if resp.Status != 201 {
		return "", statusError(resp.Status)
	}
	var object struct {
		SHA string `json:"sha"`
	}
	if json.Unmarshal(resp.Body, &object) != nil || !objectSHA.MatchString(object.SHA) {
		return "", errors.New("unexpected GitHub response")
	}
	return object.SHA, nil
}

func readBlob(ctx context.Context, gh GitHub, path string) ([]byte, error) {
	var blob struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := getJSON(ctx, gh, path, &blob); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", ""))
	if blob.Encoding != "base64" || err != nil {
		return nil, errors.New("unexpected GitHub blob response")
	}
	return data, nil
}

type action int

const (
	keepFile action = iota
	deleteFile
	rewriteFile
)

// verdict is what judge decided for one reply file.
type verdict struct {
	action  action
	reason  string
	content string // the new text, for rewriteFile
}

// judge says what can happen to a reply file. Nothing can unless every line in
// it belongs to local jobs of repo. Lines of unfinished jobs are kept. Lines of
// finished jobs can be dropped if stored in their job, except each job's latest
// reply. An unlabelled SessionStart of a shared session belongs to no one job
// and carries no reply, so it can go. A file left with no lines is deleted.
// Dropped lines are not needed to link a hook session: poll saved that link in
// the job when it stored them.
func judge(s *Store, repo string, data []byte) verdict {
	keep := func(reason string) verdict { return verdict{action: keepFile, reason: reason} }
	var records []hookRecord
	var lines [][]byte
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		parsed := parseRecords(line)
		if len(parsed) != 1 {
			return keep("holds a line sb does not recognise")
		}
		records, lines = append(records, parsed[0]), append(lines, line)
	}
	if len(records) == 0 {
		return keep("holds no reply records")
	}
	// A nil owner marks a line that no job needs.
	owners := make([]*Job, len(records))
	for i, r := range records {
		var match []*Job
		if r.Token == "" {
			match = sessionJobs(s, repo, r.SessionID)
			if len(match) > 1 {
				holders := slices.DeleteFunc(slices.Clone(match), func(j *Job) bool { return !stored(j, r) })
				if len(holders) == 0 && r.Event == "SessionStart" {
					continue
				}
				match = holders
			}
		} else {
			for k := range s.Jobs {
				if j := &s.Jobs[k]; strings.EqualFold(j.Repo, repo) && j.Token == r.Token {
					match = append(match, j)
				}
			}
		}
		if len(match) != 1 {
			return keep("not only from local sb cloud jobs")
		}
		owners[i] = match[0]
	}
	// A turn whose send has an unknown outcome may still be answered.
	finished := func(j *Job) bool { return j.State == "ok" && !j.Unfinished() }
	for i, r := range records {
		if j := owners[i]; j != nil && finished(j) && !stored(j, r) {
			return keep("holds replies not stored locally (job " + j.ID + "); run sb cloud poll")
		}
	}
	// Per finished job, the newest of its latest replies here, and the newest of
	// those answering its latest turn: they differ only if replies arrived out
	// of order.
	newest, answer := map[*Job]int{}, map[*Job]int{}
	var ids, unfinished []string
	latest := func(m map[*Job]int, i int) {
		if k, ok := m[owners[i]]; !ok || !before(records[i].Timestamp, records[k].Timestamp) {
			m[owners[i]] = i
		}
	}
	for i, r := range records {
		j := owners[i]
		switch {
		case j == nil:
		case !finished(j):
			if !slices.Contains(unfinished, j.ID) {
				unfinished = append(unfinished, j.ID)
			}
		case latestReply(j, r):
			if _, ok := newest[j]; !ok {
				ids = append(ids, j.ID)
			}
			latest(newest, i)
			if r.Token != "" && r.Turn >= j.Turn {
				latest(answer, i)
			}
		}
	}
	var out bytes.Buffer
	dropped := 0
	for i, line := range lines {
		j := owners[i]
		n, isNewest := newest[j]
		a, isAnswer := answer[j]
		if j != nil && (!finished(j) || isNewest && n == i || isAnswer && a == i) {
			out.Write(line)
			out.WriteByte('\n') // the hook appends the next turn here
		} else {
			dropped++
		}
	}
	switch {
	case out.Len() == 0:
		return verdict{action: deleteFile, reason: "superseded: all its replies are stored locally, and newer ones are elsewhere"}
	case dropped == 0 && len(unfinished) > 0:
		return keep("job " + strings.Join(unfinished, ", ") + " is not finished")
	case dropped == 0:
		return keep("holds only the latest reply of job " + strings.Join(ids, ", "))
	}
	var kept []string
	if len(ids) > 0 {
		kept = append(kept, "the latest reply of job "+strings.Join(ids, ", "))
	}
	if len(unfinished) > 0 {
		kept = append(kept, "all lines of unfinished job "+strings.Join(unfinished, ", "))
	}
	return verdict{action: rewriteFile, content: out.String(), reason: fmt.Sprintf("drops %d older lines, keeps %s", dropped, strings.Join(kept, " and "))}
}

// latestReply reports whether r answers the job's latest turn or is as new as
// the newest Stop reply stored.
func latestReply(j *Job, r hookRecord) bool {
	if r.Event != "Stop" {
		return false
	}
	if r.Token != "" && r.Turn >= j.Turn {
		return true
	}
	for i := len(j.Replies) - 1; i >= 0; i-- {
		if last := j.Replies[i]; last.Event == "Stop" {
			return !before(r.Timestamp, last.Timestamp)
		}
	}
	// No stored Stop reply to compare with.
	return true
}

// stored reports whether the job holds r, as apply would have recorded it.
func stored(j *Job, r hookRecord) bool {
	// A prompt record carries nothing that needs keeping.
	if r.Event == promptEvent {
		return true
	}
	if r.Token == "" {
		r.Turn = 0
	}
	want := jobs.CloudReply{Turn: r.Turn, Event: r.Event, Timestamp: r.Timestamp, Message: clip(r.Message)}
	return slices.Contains(j.Replies, want)
}
