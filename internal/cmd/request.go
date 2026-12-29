package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"switchboard/internal/state"
)

var validRequestID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func machineError(target *string) string {
	if target == nil || *target == "" || strings.EqualFold(*target, "local") {
		return ""
	}
	host, err := os.Hostname()
	short, _, _ := strings.Cut(host, ".")
	if err == nil && (strings.EqualFold(*target, host) || strings.EqualFold(*target, short)) {
		return ""
	}
	return fmt.Sprintf("machine %q is not this machine (%s) and switchboard cannot reach other machines; refusing to run locally", *target, host)
}

type requestRecord struct {
	ID          string         `json:"id"`
	Kind        string         `json:"kind"`
	Fingerprint string         `json:"fingerprint"`
	State       string         `json:"state"`
	PID         int            `json:"pid"`
	StartedAt   time.Time      `json:"started_at"`
	ExitCode    *int           `json:"exit_code,omitempty"`
	Stdout      []byte         `json:"stdout"`
	Stderr      []byte         `json:"stderr"`
	Truncated   bool           `json:"truncated,omitempty"`
	Report      *execReport    `json:"report,omitempty"`
	Launch      map[string]any `json:"launch,omitempty"`
	// StopAt is the cap an unlaunched request was refused under.
	StopAt *float64 `json:"stop_at,omitempty"`
}

// requestUnlaunched is the state of a request that was refused before any
// launch and may run again. Its record keeps only the request's identity and
// its --stop-at cap, which a retry must not drop or raise.
const requestUnlaunched = "unlaunched"

type capture struct {
	data      []byte
	truncated bool
}

func (b *capture) Write(p []byte) (int, error) {
	n := min(len(p), 4<<20-len(b.data))
	b.data = append(b.data, p[:n]...)
	b.truncated = b.truncated || n < len(p)
	return len(p), nil
}

func (a *App) requestPath(kind, id string) string {
	base := filepath.Dir(state.Path(a.Home, a.value("XDG_STATE_HOME")))
	return filepath.Join(base, "requests", fmt.Sprintf("%s-%x.json", kind, sha256.Sum256([]byte(id))))
}

// Keep the lock on a separate inode because SaveJSON replaces the record.
// The value receiver isolates the streaming writers from subsequent calls.
func (a App) once(c CLI, kind string, fields []string, run func(*App) int) int {
	id := *c.ClientRequestID
	path := a.requestPath(kind, id)
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return a.fail(1, "cannot create request directory")
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return a.fail(1, "cannot open request lock")
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX) != nil {
		return a.fail(1, "cannot lock request")
	}
	machine := ""
	if c.Machine != nil {
		machine = *c.Machine
	}
	hash := sha256.New()
	for _, v := range append(fields, machine) {
		fmt.Fprintf(hash, "%d:%s", len(v), v)
	}
	fingerprint := fmt.Sprintf("%x", hash.Sum(nil))
	var rec requestRecord
	data, err := os.ReadFile(path)
	exists := !os.IsNotExist(err)
	if exists {
		if err != nil || json.Unmarshal(data, &rec) != nil || rec.ID != id || rec.Kind != kind {
			return a.fail(1, "cannot read request record")
		}
		if rec.Fingerprint != fingerprint {
			return a.fail(2, "clientRequestId already used for a different request")
		}
	}
	if exists && rec.State != requestUnlaunched {
		// With the lock acquired, no writer can still be finishing this record.
		if rec.State != "done" || rec.ExitCode == nil {
			return a.fail(1, "earlier run with this clientRequestId did not finish and will not be re-run automatically")
		}
		if a.report != nil && rec.Report != nil {
			*a.report = *rec.Report
		}
		a.Out.Write(rec.Stdout)
		a.Err.Write(rec.Stderr)
		if rec.Truncated {
			a.diagnostic("replayed output was truncated")
		}
		return *rec.ExitCode
	}
	limit := stopAt(c)
	if exists {
		// Only unlaunched records reach here. Leave them as they are on refusal.
		if rec.StopAt == nil {
			return a.fail(2, "clientRequestId has no recorded --stop-at cap; nothing launched, so use a new ID")
		}
		if limit == nil || *limit > *rec.StopAt {
			return a.fail(2, fmt.Sprintf("clientRequestId was refused under --stop-at %g%%; retry with --stop-at %g or lower", *rec.StopAt, *rec.StopAt))
		}
	}
	rec = requestRecord{ID: id, Kind: kind, Fingerprint: fingerprint, State: "running", PID: os.Getpid(), StartedAt: time.Now().UTC()}
	if state.SaveJSON(path, rec) != nil {
		return a.fail(1, "cannot save running request")
	}
	if kind == "exec" && a.report == nil {
		a.report = &execReport{Handoffs: []handoffStep{}}
	}
	var out, diag capture
	a.Out = io.MultiWriter(&out, a.Out)
	a.Err = io.MultiWriter(&diag, a.Err)
	a.retryable = false // an App may serve more than one request
	code := run(&a)
	rec.State, rec.ExitCode = "done", &code
	rec.Stdout, rec.Stderr, rec.Truncated = out.data, diag.data, out.truncated || diag.truncated
	rec.Report, rec.Launch = a.report, a.rexLaunch
	if a.retryable {
		rec = requestRecord{ID: id, Kind: kind, Fingerprint: fingerprint, State: requestUnlaunched, PID: rec.PID, StartedAt: rec.StartedAt, StopAt: limit}
	}
	if state.SaveJSON(path, rec) != nil {
		return a.fail(1, "cannot save completed request; do not retry with another ID")
	}
	return code
}
