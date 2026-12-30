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
}

// hookRecord is one line written by the reply hook.
type hookRecord struct {
	Token     string `json:"job_token"`
	Turn      int    `json:"turn"`
	SessionID string `json:"session_id"`
	Event     string `json:"hook_event_name"`
	Timestamp string `json:"timestamp"`
	Message   string `json:"message"`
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
	next := RepoCache{ETag: resp.ETag, LastSHA: ref.Object.SHA, Blobs: cache.Blobs}
	var records []hookRecord
	if ref.Object.SHA != cache.LastSHA {
		var tree struct {
			Truncated bool `json:"truncated"`
			Tree      []struct {
				Path string `json:"path"`
				Type string `json:"type"`
				SHA  string `json:"sha"`
			} `json:"tree"`
		}
		if err := getJSON(ctx, gh, base+"trees/"+ref.Object.SHA+"?recursive=1", &tree); err != nil {
			return result, err
		}
		if tree.Truncated {
			return result, errors.New("replies branch is too large for GitHub to list; delete old files from it")
		}
		next.Blobs = map[string]string{}
		read := 0
		for _, entry := range tree.Tree {
			if entry.Type != "blob" || !replyPath.MatchString(entry.Path) || !objectSHA.MatchString(entry.SHA) {
				continue
			}
			if cache.Blobs[entry.Path] == entry.SHA {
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
			if err := getJSON(ctx, gh, base+"blobs/"+entry.SHA, &blob); err != nil {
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
		if unchanged {
			s.Repos[key] = next
		}
		return nil
	})
	return result, err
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
		if json.Unmarshal(line, &r) != nil || r.Event != "Stop" && r.Event != "SessionStart" {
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
	add := func(j *Job, r hookRecord) {
		reply := jobs.CloudReply{Turn: r.Turn, Event: r.Event, Timestamp: r.Timestamp, Message: clip(r.Message)}
		if slices.Contains(j.Replies, reply) {
			return
		}
		// An older reply that fell off the capped list must not count as new.
		if len(j.Replies) == maxReplies && before(reply.Timestamp, j.Replies[0].Timestamp) {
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
		if r.Token != "" || r.SessionID == "" {
			continue
		}
		var match []*Job
		for i := range s.Jobs {
			if j := &s.Jobs[i]; mine(j) && (j.HookSessionID == r.SessionID || j.SessionID == r.SessionID) {
				match = append(match, j)
			}
		}
		if len(match) == 1 {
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
