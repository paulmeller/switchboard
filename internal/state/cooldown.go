package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Cooldown reason values. Only these fixed labels are ever stored.
const (
	SetByAuto   = "auto"
	SetByManual = "manual"

	KindManual    = "manual"
	KindCredits   = "out_of_credits"
	SourceManual  = "manual"
	SourceUsage   = "live usage"
	SourceDefault = "default"

	// MaxCooldown bounds both manual and automatic cooldowns.
	MaxCooldown = 720 * time.Hour
)

// Reason explains one cooldown in the cooldown-meta.json sidecar, keyed by
// account. cooldowns.json stays authoritative and unchanged in format.
type Reason struct {
	Until  time.Time `json:"until"`
	Kind   string    `json:"kind"`
	Source string    `json:"source"`
	SetBy  string    `json:"set_by"`
}

type Reasons map[string]Reason

// MetaPath is the sidecar beside the cooldown state file.
func MetaPath(path string) string { return filepath.Join(filepath.Dir(path), "cooldown-meta.json") }

// LoadReasons is best effort: a missing or invalid sidecar only hides reasons.
func LoadReasons(path string) Reasons {
	r := Reasons{}
	b, err := os.ReadFile(MetaPath(path))
	if err != nil || json.Unmarshal(b, &r) != nil || r == nil {
		return Reasons{}
	}
	return r
}

// For returns the stored reason only if it describes the active cooldown, so a
// stale entry (for example after an older sb rewrote the state) is ignored.
func (r Reasons) For(id string, until time.Time) (Reason, bool) {
	v, ok := r[id]
	if !ok || !v.Until.Equal(until) || !safeLabel(v) {
		return Reason{}, false
	}
	return v, true
}

func safeLabel(r Reason) bool {
	switch r.Kind {
	case KindManual, KindCredits, "rate_limit", "usage_limit":
	default:
		return false
	}
	switch r.Source {
	case SourceManual, SourceUsage, SourceDefault, "claude output", "codex output", "agy output", "grok output":
	default:
		return false
	}
	return r.SetBy == SetByAuto || r.SetBy == SetByManual
}

// Update runs a locked read-modify-write of the cooldowns and their reasons,
// so concurrent runs cannot drop each other's entries. The change function
// returns false to leave the files untouched.
func Update(path string, change func(State, Reasons) bool) error {
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o700) != nil {
		return errors.New("cannot create state directory")
	}
	lock, err := os.OpenFile(filepath.Join(dir, "cooldowns.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return errors.New("cannot lock cooldown state")
	}
	defer lock.Close() // closing releases the lock
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX) != nil {
		return errors.New("cannot lock cooldown state")
	}
	s, err := Load(path)
	if err != nil {
		return err
	}
	r := LoadReasons(path)
	if !change(s, r) {
		return nil
	}
	if err := Save(path, s); err != nil {
		return err
	}
	return SaveJSON(MetaPath(path), r)
}
