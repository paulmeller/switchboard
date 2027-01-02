// Package cloud starts Claude Code cloud sessions with the genuine CLI and
// collects their replies from a repository's replies branch.
package cloud

import (
	"cmp"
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
	// Role keeps kinds of work apart: a session only takes jobs of one role.
	Role string `json:"role,omitempty"`
	// Ticket is free text; one unfinished job per repository, ticket and role.
	Ticket string `json:"ticket,omitempty"`
	// Turn is the latest turn known to be sent; NextTurn is the next to use.
	// They differ after a send whose outcome is unknown.
	Turn     int `json:"turn"`
	NextTurn int `json:"next_turn"`
	// RepliedTurn is the highest turn that has had a Stop reply, kept after the
	// reply leaves Replies.
	RepliedTurn int `json:"replied_turn,omitempty"`
	// PendingTurn is a turn being sent, or whose delivery is unknown.
	PendingTurn int `json:"pending_turn,omitempty"`
	// Launch is empty once the first send has ended. While sb cloud claude is
	// running it is launchReserved, then launchSending.
	Launch string `json:"launch,omitempty"`
	// SentAt is when the latest turn was sent; SeenAt is the newest hook record.
	SentAt time.Time `json:"sent_at,omitzero"`
	SeenAt time.Time `json:"seen_at,omitzero"`
	// Reused says the job went into a session that already existed, and
	// SessionHook is the reply hook version that session had shown.
	Reused      bool `json:"reused,omitempty"`
	SessionHook int  `json:"session_hook,omitempty"`
	// Work is the checkout as the latest Stop record, at WorkAt, reported it.
	Work   *Work     `json:"work,omitempty"`
	WorkAt time.Time `json:"work_at,omitzero"`
	// ClosedAt is when the job was abandoned here. The cloud session is not
	// stopped by that.
	ClosedAt    *time.Time `json:"closed_at,omitempty"`
	CloseReason string     `json:"close_reason,omitempty"`
	// TakenOverBy and TookOver link the two jobs of a --take-over.
	TakenOverBy    string   `json:"taken_over_by,omitempty"`
	TookOver       []string `json:"took_over,omitempty"`
	TakeOverReason string   `json:"take_over_reason,omitempty"`
	// Started and Quiet are worked out for output only, by Annotate.
	Started *bool `json:"started,omitempty"`
	Quiet   bool  `json:"quiet,omitempty"`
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

// Unfinished reports whether a sent turn, or one that may have been sent, has
// no reply.
func (j Job) Unfinished() bool { return !j.Replied(j.Turn) || j.PendingTurn > j.Turn }

// Open is an unfinished job that has not been closed.
func (j Job) Open() bool { return j.ClosedAt == nil && j.Unfinished() }

// QuietSince reports an open job without a sign of life for longer than after.
// A job whose launch is still running is not quiet.
func (j Job) QuietSince(now time.Time, after time.Duration) bool {
	return j.Launch == "" && j.Open() && now.Sub(latest(j.SentAt, j.SeenAt)) > after
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Annotate returns the job with Started and Quiet set. Started stays unknown
// unless a hook record arrived, or the hook is known to report prompts.
func (s *Store) Annotate(j Job, now time.Time, quiet time.Duration) Job {
	j.Started, j.Quiet = nil, j.QuietSince(now, quiet)
	hook := j.SessionHook
	if !j.Reused {
		hook = s.Hooks[strings.ToLower(j.Repo)].Version
	}
	switch {
	case !j.SeenAt.IsZero() || j.RepliedTurn > 0:
		started := true
		j.Started = &started
	case hook >= hookVersion:
		j.Started = new(bool)
	}
	return j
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
	summary := j.Summary
	switch {
	case j.ClosedAt != nil:
		summary += "; closed here (the cloud session is not stopped)"
	case j.Started != nil && !*j.Started:
		summary += "; not started"
	}
	if j.Quiet {
		summary += "; no reply for a while"
	}
	return jobs.Record{ID: j.ID, Repo: j.Repo, Job: "cloud", State: j.State, UpdatedAt: j.UpdatedAt.UTC(), Summary: summary, SessionID: j.SessionID, SessionURL: j.SessionURL, Replies: j.Replies, Role: j.Role, Ticket: j.Ticket, Started: j.Started, Quiet: j.Quiet, ClosedAt: j.ClosedAt}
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
	// Sessions holds the pool of each repository and account. It is always
	// written, as a list: an older sb expects an object there, so it refuses the
	// file instead of rewriting it without the fields it does not know.
	Sessions sessionList `json:"sessions"`
	// Hooks is the reply hook version of each repository's newest record.
	Hooks map[string]HookSeen `json:"hooks,omitempty"`
}

// HookSeen is a reply hook version and the time of the record showing it.
type HookSeen struct {
	Version int       `json:"version"`
	At      time.Time `json:"at"`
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

// Load reads a complete snapshot; a missing file is an empty store. Launches
// whose sb process is gone are resolved in it, and written by the next Update.
func Load(path string) (Store, error) {
	s, err := read(path)
	if err == nil {
		s.reap(path)
	}
	return s, err
}

func read(path string) (Store, error) {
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
		j.Role = cmp.Or(j.Role, DefaultRole)
		// Files written before sent_at: a turn reserved beyond the latest one
		// known sent may still be answered.
		if j.SentAt.IsZero() {
			j.SentAt = latest(j.CreatedAt, j.UpdatedAt)
			if j.NextTurn > j.Turn+1 {
				j.PendingTurn = j.NextTurn - 1
			}
		}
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
	s, err := read(path)
	if err != nil {
		return err
	}
	gone := s.reap(path)
	if err := change(&s); err != nil {
		return err
	}
	s.prune()
	if s.Sessions == nil {
		s.Sessions = sessionList{}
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
	for _, id := range gone {
		_ = os.Remove(launchLock(path, id))
	}
	return nil
}

// prune keeps at most maxJobs, dropping the oldest finished or closed ones.
// Open jobs are never dropped, nor is the last job of a pooled session, which
// says whether the session holds work.
func (s *Store) prune() {
	slices.SortStableFunc(s.Jobs, func(a, b Job) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	excess := len(s.Jobs) - maxJobs
	if excess <= 0 {
		return
	}
	keep := map[string]bool{}
	for _, v := range s.Sessions {
		if j := s.lastJob(v); j != nil {
			keep[j.ID] = true
		}
	}
	for i := len(s.Jobs) - 1; i >= 0 && excess > 0; i-- {
		if j := s.Jobs[i]; !j.Open() && !keep[j.ID] {
			s.Jobs = slices.Delete(s.Jobs, i, i+1)
			excess--
		}
	}
}
