// Package cloud starts Claude Code cloud sessions with the genuine CLI and
// collects their replies from a repository's replies branch.
package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"switchboard/internal/jobs"
)

const (
	maxJobs       = 200
	maxReplies    = 50
	maxReplyBytes = 16 << 10
)

// Job is one task sb sent to a cloud session. Several jobs can share one.
type Job struct {
	ID         string `json:"id"`
	Token      string `json:"job_token"`
	Repo       string `json:"repo"`
	Account    string `json:"account"`
	Cwd        string `json:"cwd"`
	Title      string `json:"title,omitempty"`
	SessionID  string `json:"session_id"`
	SessionURL string `json:"session_url"`
	// HookSessionID is the id the session's hooks report, seen on its first
	// reply carrying the job token.
	HookSessionID string `json:"hook_session_id,omitempty"`
	// Turn is the latest turn known to be sent; NextTurn is the next to use.
	// They differ after a send whose outcome is unknown.
	Turn     int `json:"turn"`
	NextTurn int `json:"next_turn"`
	// RepliedTurn is the highest turn that has had a Stop reply, kept after the
	// reply leaves Replies.
	RepliedTurn int `json:"replied_turn,omitempty"`
	// SkippedFile is this job's reply file when it is too large to read.
	SkippedFile string            `json:"skipped_file,omitempty"`
	State       string            `json:"state"`
	Summary     string            `json:"summary"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	Replies     []jobs.CloudReply `json:"replies,omitempty"`
}

// Replied reports whether turn has a Stop reply.
func (j Job) Replied(turn int) bool {
	return turn > 0 && turn == j.RepliedTurn ||
		slices.ContainsFunc(j.Replies, func(r jobs.CloudReply) bool { return r.Event == "Stop" && r.Turn == turn })
}

// Refresh derives State and Summary from the latest sent turn.
func (j *Job) Refresh() {
	if j.Replied(j.Turn) {
		j.State, j.Summary = "ok", fmt.Sprintf("turn %d replied", j.Turn)
	} else {
		j.State, j.Summary = "running", fmt.Sprintf("turn %d awaiting reply", j.Turn)
	}
	if j.SkippedFile != "" {
		j.Summary += "; reply file too large, skipped"
	}
}

// Record projects the job onto the shared job status record.
func (j Job) Record() jobs.Record {
	return jobs.Record{ID: j.ID, Repo: j.Repo, Job: "cloud", State: j.State, UpdatedAt: j.UpdatedAt.UTC(), Summary: j.Summary, SessionID: j.SessionID, SessionURL: j.SessionURL, Replies: j.Replies}
}

// RepoCache is the polling position in one repository's replies branch.
type RepoCache struct {
	ETag    string `json:"etag,omitempty"`
	LastSHA string `json:"last_sha,omitempty"`
	// Blobs holds the reply files already dealt with, by path.
	Blobs map[string]string `json:"blobs,omitempty"`
	// Skipped holds those that were too large to read.
	Skipped []SkippedFile `json:"skipped,omitempty"`
}

// Store is the content of cloud-jobs.json.
type Store struct {
	Jobs  []Job                `json:"jobs"`
	Repos map[string]RepoCache `json:"repos,omitempty"`
	// Sessions holds the shared session of each repository and account.
	Sessions map[string]SharedSession `json:"sessions,omitempty"`
}

// ErrUnknownJob means no job has the id, token or session id.
var ErrUnknownJob = errors.New("unknown cloud job; see sb jobs")

// Lookup returns the job with that sb id, job token or Claude session id. A
// session id that several jobs share is refused.
func (s *Store) Lookup(key string) (*Job, error) {
	if key == "" {
		return nil, ErrUnknownJob
	}
	var shared []*Job
	for i := range s.Jobs {
		j := &s.Jobs[i]
		if j.ID == key || j.Token == key {
			return j, nil
		}
		if j.SessionID == key {
			shared = append(shared, j)
		}
	}
	switch len(shared) {
	case 0:
		return nil, ErrUnknownJob
	case 1:
		return shared[0], nil
	}
	ids := make([]string, len(shared))
	for i, j := range shared {
		ids[i] = j.ID
	}
	return nil, fmt.Errorf("ambiguous session id: it is shared by jobs %s; pass an sb job id or job token", strings.Join(ids, ", "))
}

// Find is Lookup without the reason for a miss.
func (s *Store) Find(key string) *Job {
	j, _ := s.Lookup(key)
	return j
}

// Add records a new job. The repository is read again in full on the next poll,
// in case its first reply was consumed before the job was recorded.
func (s *Store) Add(j Job) {
	s.Jobs = append(s.Jobs, j)
	delete(s.Repos, strings.ToLower(j.Repo))
}

// Load reads a complete snapshot; a missing file is an empty store.
func Load(path string) (Store, error) {
	s := Store{Jobs: []Job{}, Repos: map[string]RepoCache{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil || json.Unmarshal(b, &s) != nil {
		return s, errors.New("cannot read cloud jobs state")
	}
	// Files written before replied_turn say it through their replies.
	for i := range s.Jobs {
		j := &s.Jobs[i]
		for _, r := range j.Replies {
			if r.Event == "Stop" {
				j.RepliedTurn = max(j.RepliedTurn, r.Turn)
			}
		}
	}
	if s.Repos == nil {
		s.Repos = map[string]RepoCache{}
	}
	return s, nil
}

// Update applies change under an exclusive lock and replaces the file
// atomically. Nothing is written when change fails.
func Update(path string, change func(*Store) error) error {
	fail := errors.New("cannot write cloud jobs state")
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o700) != nil || filepath.Base(dir) == "switchboard" && os.Chmod(dir, 0o700) != nil {
		return fail
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fail
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX) != nil {
		return fail
	}
	s, err := Load(path)
	if err != nil {
		return err
	}
	if err := change(&s); err != nil {
		return err
	}
	slices.SortStableFunc(s.Jobs, func(a, b Job) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	if len(s.Jobs) > maxJobs {
		s.Jobs = s.Jobs[:maxJobs]
	}
	tmp, err := os.CreateTemp(dir, ".cloud-jobs-*")
	if err != nil {
		return fail
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(s)
	if closeErr := tmp.Close(); err != nil || closeErr != nil || os.Rename(tmp.Name(), path) != nil {
		return fail
	}
	return nil
}
