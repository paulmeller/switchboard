package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// SharedSession is the long-running cloud session that new jobs of one
// repository and account are sent into. It is stored apart from the jobs, so
// that forgetting it keeps them.
type SharedSession struct {
	Repo       string    `json:"repo"`
	Account    string    `json:"account"`
	SessionID  string    `json:"session_id"`
	SessionURL string    `json:"session_url"`
	Title      string    `json:"title,omitempty"`
	JobsSent   int       `json:"jobs_sent"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsed   time.Time `json:"last_used"`
}

func sharedKey(repo, account string) string { return strings.ToLower(repo) + " " + account }

// Shared returns the stored session of repo and account.
func (s *Store) Shared(repo, account string) (SharedSession, bool) {
	v, ok := s.Sessions[sharedKey(repo, account)]
	return v, ok && v.SessionID != ""
}

// SetShared stores v in place of any session of its repository and account.
func (s *Store) SetShared(v SharedSession) {
	if s.Sessions == nil {
		s.Sessions = map[string]SharedSession{}
	}
	s.Sessions[sharedKey(v.Repo, v.Account)] = v
}

// TouchShared notes a message sent to session id of repo, if it is still
// stored. newJob counts it as another job sent.
func (s *Store) TouchShared(repo, id string, now time.Time, newJob bool) {
	for key, v := range s.Sessions {
		if v.SessionID == id && strings.EqualFold(v.Repo, repo) {
			v.LastUsed = now
			if newJob {
				v.JobsSent++
			}
			s.Sessions[key] = v
		}
	}
}

// ListShared returns the stored sessions, ordered by repository and account. An
// empty repo or account matches all.
func (s *Store) ListShared(repo, account string) []SharedSession {
	out := []SharedSession{}
	for _, v := range s.Sessions {
		if (repo == "" || strings.EqualFold(v.Repo, repo)) && (account == "" || v.Account == account) {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, func(a, b SharedSession) int {
		return strings.Compare(sharedKey(a.Repo, a.Account), sharedKey(b.Repo, b.Account))
	})
	return out
}

// ForgetShared drops the sessions ListShared would return, and returns them.
// Jobs are kept.
func (s *Store) ForgetShared(repo, account string) []SharedSession {
	out := s.ListShared(repo, account)
	for _, v := range out {
		delete(s.Sessions, sharedKey(v.Repo, v.Account))
	}
	return out
}

// LockShared makes launches into the shared session of repo and account take
// turns, so that two at once do not both create one. The state directory of
// path must exist. The returned function releases the lock.
func LockShared(ctx context.Context, path, repo, account string) (func(), error) {
	sum := sha256.Sum256([]byte(sharedKey(repo, account)))
	f, err := os.OpenFile(path+".session-"+hex.EncodeToString(sum[:8])+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.New("cannot lock the shared cloud session")
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, errors.New("cannot lock the shared cloud session")
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, errors.New("interrupted while another sb was starting a job in this cloud session; nothing was sent")
		case <-time.After(100 * time.Millisecond):
		}
	}
}
