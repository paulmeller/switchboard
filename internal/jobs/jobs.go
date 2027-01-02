// Package jobs stores local runs and projects Rex windows onto the same status records.
package jobs

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"switchboard/internal/rex"
)

type Record struct {
	ID        string    `json:"id"`
	Repo      string    `json:"repo"`
	Job       string    `json:"job"`
	State     string    `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
	ExitCode  *int      `json:"exit_code"`
	Summary   string    `json:"summary"`
	// Set only on cloud sessions.
	SessionID  string       `json:"session_id,omitempty"`
	SessionURL string       `json:"session_url,omitempty"`
	Replies    []CloudReply `json:"replies,omitempty"`
	Role       string       `json:"role,omitempty"`
	Ticket     string       `json:"ticket,omitempty"`
	// Started is absent when it is not known whether the session began the job.
	Started  *bool      `json:"started,omitempty"`
	Quiet    bool       `json:"quiet,omitempty"`
	ClosedAt *time.Time `json:"closed_at,omitempty"`
}

// CloudReply is one hook event reported by a cloud session. Message is text
// written by the remote session: treat it as untrusted.
type CloudReply struct {
	Turn      int    `json:"turn"`
	Event     string `json:"hook_event_name"`
	Timestamp string `json:"timestamp"`
	Message   string `json:"message"`
}

var prompt = regexp.MustCompile(`(?i)\b((user )?(approval|confirmation|auth(entication|orization)?|log[ -]?in|sign[ -]?in|(user )?input) (is )?required|waiting for (user )?(input|approval|confirmation)|not (logged in|authenticated|signed in)|please (authenticate|enter|log in|sign in|confirm|approve)|do you want to (continue|proceed)|requires (your )?approval)\b|\[y/n\]|\(y/n\)`)

func Outcome(code int, tails ...[]byte) string {
	if code == 0 {
		return "ok"
	}
	for _, tail := range tails {
		if prompt.Match(tail) {
			return "needs_input"
		}
	}
	return "failed"
}

func Start(repo, label string) Record {
	return Record{ID: rand.Text(), Repo: repo, Job: label, State: "running", UpdatedAt: time.Now().UTC(), Summary: "running"}
}

func (r *Record) Finish(state string, code int) {
	r.State, r.ExitCode, r.UpdatedAt = state, &code, time.Now().UTC()
	r.Summary = summary(state, &code)
}

func summary(state string, code *int) string {
	if code == nil {
		return state
	}
	return fmt.Sprintf("%s (exit %d)", state, *code)
}

func Rex(repo, name string, j *rex.Job) Record {
	stamp := j.FinishedAt
	if stamp == "" {
		stamp = j.StartedAt
	}
	t, _ := time.Parse(time.RFC3339, stamp)
	return Record{ID: "rex:" + repo + ":" + j.WindowID + ":" + j.BlockID, Repo: repo, Job: name, State: j.State, UpdatedAt: t.UTC(), ExitCode: j.ExitCode, Summary: summary(j.State, j.ExitCode)}
}

func Sort(rows []Record) {
	slices.SortFunc(rows, func(a, b Record) int {
		if n := b.UpdatedAt.Compare(a.UpdatedAt); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
}

type File struct {
	Jobs []Record `json:"jobs"`
}

func Load(path string) (File, error) {
	f := File{Jobs: []Record{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	err = json.Unmarshal(b, &f)
	return f, err
}

// Readers see complete snapshots. Only writers need the separate lock inode.
func Save(path string, r Record) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	f, err := Load(path)
	if err != nil {
		return err
	}
	f.Jobs = append(slices.DeleteFunc(f.Jobs, func(old Record) bool { return old.ID == r.ID }), r)
	Sort(f.Jobs)
	if len(f.Jobs) > 200 {
		f.Jobs = f.Jobs[:200]
	}
	tmp, err := os.CreateTemp(dir, ".jobs-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(f)
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), path)
}

// Filter returns a newest-first snapshot with an exclusive time bound.
func (f File) Filter(since *time.Time, repo, state string, limit *int) File {
	out := File{Jobs: []Record{}}
	for _, r := range f.Jobs {
		if since != nil && !r.UpdatedAt.After(*since) || repo != "" && r.Repo != repo || state != "" && r.State != state {
			continue
		}
		out.Jobs = append(out.Jobs, r)
	}
	Sort(out.Jobs)
	if limit != nil && *limit >= 0 && *limit < len(out.Jobs) {
		out.Jobs = out.Jobs[:*limit]
	}
	return out
}
