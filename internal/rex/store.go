package rex

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type Job struct {
	WindowID   string `json:"window_id"`
	BlockID    string `json:"block_id"`
	Log        string `json:"log"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at,omitempty"`
	ExitCode   *int   `json:"exit_code"`
	State      string `json:"state"` // running|ok|failed|needs_input|closed
}
type Repo struct {
	SessionID    string          `json:"session_id"`
	HomeWindowID string          `json:"home_window_id"`
	Jobs         map[string]*Job `json:"jobs"`
}
type File struct {
	Version int              `json:"version"`
	Server  string           `json:"server"`
	Repos   map[string]*Repo `json:"repos"`
}

type Store struct {
	Path, Server string
}

func (s Store) Load() (*File, error) {
	f := &File{Version: 1, Repos: map[string]*Repo{}}
	b, err := os.ReadFile(s.Path)
	if os.IsNotExist(err) {
		return f, nil
	}
	if err != nil {
		return nil, errors.New("cannot read rex state")
	}
	if json.Unmarshal(b, f) != nil || f.Version != 1 {
		return nil, errors.New("invalid rex state file")
	}
	if f.Repos == nil {
		f.Repos = map[string]*Repo{}
	}
	for _, r := range f.Repos {
		if r == nil {
			return nil, errors.New("invalid rex repo")
		}
		for _, j := range r.Jobs {
			if j == nil {
				return nil, errors.New("invalid rex job")
			}
		}
		if r.Jobs == nil {
			r.Jobs = map[string]*Job{}
		}
	}
	return f, nil
}

// Update holds an exclusive flock on <path>.lock, loads, runs fn and, when fn
// succeeds, atomically replaces the state file (temp file + rename, 0600).
func (s Store) Update(fn func(*File) error) error {
	dir := filepath.Dir(s.Path)
	if os.MkdirAll(dir, 0o700) != nil {
		return errors.New("cannot create rex state directory")
	}
	lock, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return errors.New("cannot open rex state lock")
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX) != nil {
		return errors.New("cannot lock rex state")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	f, err := s.Load()
	if err != nil {
		return err
	}
	if err := fn(f); err != nil {
		return err
	}
	f.Version, f.Server = 1, s.Server
	b, _ := json.MarshalIndent(f, "", "  ")
	tmp, err := os.CreateTemp(dir, ".rex-sessions-*")
	if err != nil {
		return errors.New("cannot write rex state")
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(append(b, '\n'))
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Chmod(tmp.Name(), 0o600) != nil || os.Rename(tmp.Name(), s.Path) != nil {
		return errors.New("cannot write rex state")
	}
	return nil
}

var ErrAmbiguous = errors.New("more than one live rex session has this label; resolve it manually (never guessing)")

// EnsureSession returns the single session for slug, creating it only when
// no live session carries the label. Call inside Store.Update.
func EnsureSession(api API, f *File, slug, cwd string) (*Repo, error) {
	live, err := api.Sessions()
	if err != nil {
		return nil, fmt.Errorf("cannot list rex sessions: %w", err)
	}
	r := f.Repos[slug]
	var matches []Session
	for _, s := range live {
		if r != nil && s.ID == r.SessionID {
			return r, nil
		}
		if s.Label == slug {
			matches = append(matches, s)
		}
	}
	switch len(matches) {
	case 0:
		sid, home, err := api.NewSession(slug, cwd)
		if err != nil {
			return nil, fmt.Errorf("cannot create rex session: %w", err)
		}
		r = &Repo{SessionID: sid, HomeWindowID: home, Jobs: map[string]*Job{}}
	case 1:
		r = &Repo{SessionID: matches[0].ID, Jobs: map[string]*Job{}}
		if ws, err := api.Windows(r.SessionID); err == nil {
			for _, w := range ws {
				if w.Label == "home" && r.HomeWindowID == "" {
					r.HomeWindowID = w.ID
				}
			}
		}
	default:
		return nil, ErrAmbiguous
	}
	f.Repos[slug] = r
	return r, nil
}
