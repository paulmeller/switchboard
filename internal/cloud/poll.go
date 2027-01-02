package cloud

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"switchboard/internal/jobs"
)

const (
	repliesRef = "refs/heads/replies"
	// maxBlobs bounds the reply files read by one poll; the rest wait for the next.
	maxBlobs = 100
	// maxReplyFile keeps a blob, which GitHub sends base64-encoded, within
	// maxAPIBody. Larger reply files are skipped.
	maxReplyFile = 5 << 20
	// maxSkew is how far ahead of now a record's timestamp may be.
	maxSkew = 5 * time.Minute
	// hookVersion is what the current hook.sh stamps on its records. It reports
	// each prompt, and the checkout on Stop.
	hookVersion = 2
	promptEvent = "UserPromptSubmit"
)

var (
	replyPath = regexp.MustCompile(`^replies/[^/]+\.jsonl$`)
	objectSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// Result is the outcome of polling one repository.
type Result struct {
	Repo string `json:"repo"`
	// Status is updated, not_modified or no_branch.
	Status     string `json:"status"`
	NewReplies int    `json:"new_replies"`
	// Skipped lists the reply files on the branch that are too large to read.
	Skipped []SkippedFile `json:"skipped,omitempty"`
}

// SkippedFile is a reply file that was too large to read.
type SkippedFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// hookRecord is one line written by the reply hook.
type hookRecord struct {
	Token     string `json:"job_token"`
	Turn      int    `json:"turn"`
	SessionID string `json:"session_id"`
	Event     string `json:"hook_event_name"`
	Timestamp string `json:"timestamp"`
	Message   string `json:"message"`
	// Hook is absent from the records of the first hook.
	Hook int   `json:"hook"`
	Work *Work `json:"work"`
}

// Work is what the hook saw in the session's checkout when a turn ended. It
// holds no file names or content.
type Work struct {
	Branch string `json:"branch"`
	Head   string `json:"head"`
	// Pushed says head is on a branch of origin.
	Pushed      bool `json:"pushed"`
	Uncommitted int  `json:"uncommitted"`
	Stashes     int  `json:"stashes"`
	// UnpushedBranches counts the other local branches with commits that are on
	// no remote, and UnsafeWorktrees the other worktrees with such commits or
	// uncommitted files.
	UnpushedBranches int `json:"unpushed_branches"`
	UnsafeWorktrees  int `json:"unsafe_worktrees"`
}

// Safe says nothing the hook can see would be lost.
func (w Work) Safe() bool {
	return w.Pushed && w.Uncommitted == 0 && w.Stashes == 0 && w.UnpushedBranches == 0 && w.UnsafeWorktrees == 0
}

// Poll reads the replies branch of repo, and nothing else, and applies new
// replies to the tracked jobs in the store at path.
func Poll(ctx context.Context, gh GitHub, path, repo string, now func() time.Time) (Result, error) {
	result := Result{Repo: repo, Status: "not_modified"}
	store, err := Load(path)
	if err != nil {
		return result, err
	}
	key := strings.ToLower(repo)
	cache := store.Repos[key]
	base := "/repos/" + repo + "/git/"
	resp, err := gh.Do(ctx, "GET", base+"ref/heads/replies", cache.ETag, nil)
	if err != nil {
		return result, err
	}
	switch resp.Status {
	case 304:
		result.Skipped = cache.Skipped
		return result, nil
	case 404:
		// The branch appears with the first reply.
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
	next := RepoCache{ETag: resp.ETag, LastSHA: ref.Object.SHA, Blobs: cache.Blobs, Skipped: cache.Skipped}
	var records []hookRecord
	if ref.Object.SHA != cache.LastSHA {
		var tree struct {
			Truncated bool `json:"truncated"`
			Tree      []struct {
				Path string `json:"path"`
				Type string `json:"type"`
				SHA  string `json:"sha"`
				Size int64  `json:"size"`
			} `json:"tree"`
		}
		if err := getJSON(ctx, gh, base+"trees/"+ref.Object.SHA+"?recursive=1", &tree); err != nil {
			return result, err
		}
		if tree.Truncated {
			return result, errors.New("replies branch is too large for GitHub to list; delete old files from it")
		}
		next.Blobs, next.Skipped = map[string]string{}, nil
		skip := func(path, sha string, size int64) {
			next.Blobs[path] = sha
			next.Skipped = append(next.Skipped, SkippedFile{Path: path, Size: size})
		}
		read := 0
		for _, entry := range tree.Tree {
			if entry.Type != "blob" || !replyPath.MatchString(entry.Path) || !objectSHA.MatchString(entry.SHA) {
				continue
			}
			if entry.Size > maxReplyFile {
				skip(entry.Path, entry.SHA, entry.Size)
				continue
			}
			if cache.Blobs[entry.Path] == entry.SHA {
				// Also remember a file that only its blob fetch found too large.
				if i := slices.IndexFunc(cache.Skipped, func(f SkippedFile) bool { return f.Path == entry.Path }); i >= 0 {
					next.Skipped = append(next.Skipped, cache.Skipped[i])
				}
				next.Blobs[entry.Path] = entry.SHA
				continue
			}
			if read == maxBlobs {
				next.ETag, next.LastSHA = "", "" // finish on the next poll
				continue
			}
			read++
			var blob struct {
				Content  string `json:"content"`
				Encoding string `json:"encoding"`
			}
			if err := getJSON(ctx, gh, base+"blobs/"+entry.SHA, &blob); errors.Is(err, errTooLarge) {
				skip(entry.Path, entry.SHA, entry.Size)
				continue
			} else if err != nil {
				return result, err
			}
			data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", ""))
			if blob.Encoding != "base64" || err != nil {
				return result, errors.New("unexpected GitHub blob response")
			}
			records = append(records, parseRecords(data)...)
			next.Blobs[entry.Path] = entry.SHA
		}
		result.Status = "updated"
	}
	err = Update(path, func(s *Store) error {
		// A job added while this poll ran cleared the cache: keep it cleared.
		current := s.Repos[key]
		unchanged := current.ETag == cache.ETag && current.LastSHA == cache.LastSHA && maps.Equal(current.Blobs, cache.Blobs)
		result.NewReplies = apply(s, repo, records, now())
		noteSkipped(s, repo, next.Skipped, now())
		if unchanged {
			s.Repos[key] = next
		}
		return nil
	})
	result.Skipped = next.Skipped
	return result, err
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// replyFile is the path the hook writes for a hook session id.
func replyFile(session string) string {
	name := unsafeName.ReplaceAllString(session, "_")
	return "replies/" + name[:min(len(name), 128)] + ".jsonl"
}

// sessionJobs returns the jobs of repo that hook or cloud session id may belong
// to: those linked to or named after it, and all sharing a cloud session with
// one of them.
func sessionJobs(s *Store, repo, id string) []*Job {
	if id == "" {
		return nil
	}
	shared := map[string]bool{}
	for _, j := range s.Jobs {
		if strings.EqualFold(j.Repo, repo) && (j.HookSessionID == id || j.SessionID == id) {
			shared[j.SessionID] = true
		}
	}
	var out []*Job
	for i := range s.Jobs {
		j := &s.Jobs[i]
		if strings.EqualFold(j.Repo, repo) && (j.HookSessionID == id || j.SessionID == id || j.SessionID != "" && shared[j.SessionID]) {
			out = append(out, j)
		}
	}
	return out
}

// noteSkipped marks the jobs of repo whose session's reply file is among
// skipped, and clears the mark from the others.
func noteSkipped(s *Store, repo string, skipped []SkippedFile, now time.Time) {
	notes := map[*Job]string{}
	for _, f := range skipped {
		for _, j := range s.Jobs {
			for _, id := range []string{j.HookSessionID, j.SessionID} {
				if id != "" && f.Path == replyFile(id) {
					for _, k := range sessionJobs(s, repo, id) {
						notes[k] = f.Path
					}
				}
			}
		}
	}
	for i := range s.Jobs {
		j := &s.Jobs[i]
		if !strings.EqualFold(j.Repo, repo) {
			continue
		}
		if note := notes[j]; note != j.SkippedFile {
			j.SkippedFile, j.UpdatedAt = note, now.UTC()
			j.Refresh()
		}
	}
}

func statusError(status int) error {
	switch status {
	case 401, 403, 429:
		return fmt.Errorf("GitHub refused the request (HTTP %d): check access and rate limits", status)
	}
	return fmt.Errorf("GitHub request failed (HTTP %d)", status)
}

func getJSON(ctx context.Context, gh GitHub, path string, v any) error {
	resp, err := gh.Do(ctx, "GET", path, "", nil)
	if err != nil {
		return err
	}
	if resp.Status != 200 {
		return statusError(resp.Status)
	}
	if json.Unmarshal(resp.Body, v) != nil {
		return errors.New("unexpected GitHub response")
	}
	return nil
}

func parseRecords(data []byte) (out []hookRecord) {
	for _, line := range bytes.Split(data, []byte("\n")) {
		var r hookRecord
		if json.Unmarshal(line, &r) != nil || r.Event != "Stop" && r.Event != "SessionStart" && r.Event != promptEvent {
			continue
		}
		if _, err := time.Parse(time.RFC3339, r.Timestamp); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out
}

// apply matches records to jobs of repo and returns how many replies are new.
func apply(s *Store, repo string, records []hookRecord, now time.Time) int {
	added := 0
	changed := map[*Job]bool{}
	mine := func(j *Job) bool { return strings.EqualFold(j.Repo, repo) }
	// note takes from a record everything but the reply itself.
	note := func(j *Job, r hookRecord) {
		stamp, _ := time.Parse(time.RFC3339, r.Timestamp)
		if stamp.After(j.SeenAt) {
			j.SeenAt = stamp
			changed[j] = true
		}
		// A later record without a report makes the checkout unknown again.
		if r.Event == "Stop" && stamp.After(j.WorkAt) {
			j.Work, j.WorkAt = r.Work, stamp
			changed[j] = true
		}
		version := max(r.Hook, 1)
		if s.Hooks == nil {
			s.Hooks = map[string]HookSeen{}
		}
		if key := strings.ToLower(repo); stamp.After(s.Hooks[key].At) {
			s.Hooks[key] = HookSeen{version, stamp}
		}
		for i := range s.Sessions {
			if v := &s.Sessions[i]; inSession(*j, *v) && stamp.After(v.HookAt) {
				v.Hook, v.HookAt = version, stamp
			}
		}
	}
	add := func(j *Job, r hookRecord) {
		note(j, r)
		// A prompt is not a reply: it shows that the turn arrived.
		if r.Event == promptEvent {
			if r.Turn > j.Turn {
				j.Turn = r.Turn
				changed[j] = true
			}
			return
		}
		reply := jobs.CloudReply{Turn: r.Turn, Event: r.Event, Timestamp: r.Timestamp, Message: clip(r.Message)}
		// Completion outlives the capped list.
		if r.Event == "Stop" && r.Turn > j.RepliedTurn {
			j.RepliedTurn, j.Turn = r.Turn, max(j.Turn, r.Turn)
			changed[j] = true
		}
		if slices.Contains(j.Replies, reply) {
			return
		}
		// A reply that fell off the capped list must not count as new, or push
		// out another, including one with the same timestamp.
		if len(j.Replies) == maxReplies && !before(j.Replies[0].Timestamp, reply.Timestamp) {
			return
		}
		j.Replies = append(j.Replies, reply)
		slices.SortStableFunc(j.Replies, func(a, b jobs.CloudReply) int {
			if before(a.Timestamp, b.Timestamp) {
				return -1
			}
			if before(b.Timestamp, a.Timestamp) {
				return 1
			}
			return 0
		})
		if len(j.Replies) > maxReplies {
			j.Replies = j.Replies[len(j.Replies)-maxReplies:]
		}
		j.Turn = max(j.Turn, r.Turn)
		changed[j] = true
		added++
	}
	records = slices.DeleteFunc(slices.Clone(records), func(r hookRecord) bool {
		stamp, err := time.Parse(time.RFC3339, r.Timestamp)
		return err != nil || stamp.After(now.Add(maxSkew))
	})
	// Token records first: they link the hook session id the others rely on.
	for _, r := range records {
		if r.Token == "" {
			continue
		}
		for i := range s.Jobs {
			j := &s.Jobs[i]
			if j.Token != r.Token || !mine(j) || r.Turn < 1 || r.Turn >= j.NextTurn {
				continue
			}
			if j.HookSessionID == "" && r.SessionID != "" {
				j.HookSessionID = r.SessionID
			}
			add(j, r)
		}
	}
	for _, r := range records {
		if r.Token != "" {
			continue
		}
		// Jobs sharing a session cannot be told apart without a token.
		if match := sessionJobs(s, repo, r.SessionID); len(match) == 1 {
			// An unlabelled record says nothing about which turn it answers.
			r.Turn = 0
			add(match[0], r)
		}
	}
	for j := range changed {
		j.Refresh()
		j.UpdatedAt = now.UTC()
	}
	return added
}

func before(a, b string) bool {
	x, _ := time.Parse(time.RFC3339, a)
	y, _ := time.Parse(time.RFC3339, b)
	return x.Before(y)
}

func clip(s string) string {
	if len(s) <= maxReplyBytes {
		return s
	}
	n := maxReplyBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…[truncated]"
}
