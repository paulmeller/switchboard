package cloud

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var testLimits = Limits{PoolSize: 1, AccountLimit: 15, Quiet: time.Hour}

func testJob(id string) Job {
	return Job{ID: id, Token: "t" + id, Repo: "o/r", Account: "claude/work", Role: DefaultRole, Ticket: "K-1", NextTurn: 2}
}

// crash reserves a slot in the store at path as a separate process, then ends it
// without finishing the launch, as a crashed sb would. stage "sending" gets as
// far as running claude; "live" stays alive until its input closes.
func crash(path, stage string) {
	err := Update(path, func(s *Store) error {
		job := testJob("crashed")
		if _, err := s.Reserve(&job, Request{}, testLimits, time.Now()); err != nil {
			return err
		}
		if _, err := HoldLaunch(path, job.ID); err != nil {
			return err
		}
		return nil
	})
	if err == nil && stage == "sending" {
		err = Update(path, func(s *Store) error { return s.Sending("crashed") })
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("held")
	if stage == "live" {
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	}
	os.Exit(0) // the lock is never released by sb itself
}

func TestCrashedLaunchIsReleased(t *testing.T) {
	for _, stage := range []string{"live", "reserved", "sending"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cloud-jobs.json")
			child := exec.Command(os.Args[0])
			child.Env = append(os.Environ(), "SB_TEST_CRASH="+stage, "SB_TEST_CRASH_PATH="+path)
			in, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			if line, err := bufio.NewReader(out).ReadString('\n'); line != "held\n" {
				t.Fatal(line, err)
			}
			if stage != "live" {
				_ = child.Wait()
			}
			reserve := func() error {
				return Update(path, func(s *Store) error {
					job := testJob("next")
					job.Ticket = "K-2"
					_, err := s.Reserve(&job, Request{}, testLimits, time.Now())
					return err
				})
			}
			if stage == "live" {
				// While its process lives, the slot is held.
				var full *FullError
				if err := reserve(); !errors.As(err, &full) {
					t.Fatal(err)
				}
				_ = in.Close()
				_ = child.Wait()
			}
			if err := reserve(); err != nil {
				t.Fatal(err)
			}
			s, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			kept := s.Find("crashed")
			if stage != "sending" {
				// Nothing was sent: the job is forgotten.
				if kept != nil {
					t.Fatalf("%+v", kept)
				}
				return
			}
			// It may have been sent: the job and its ticket stay.
			if kept == nil || kept.Launch != "" || !kept.Open() || kept.Summary != "delivery of turn 1 unconfirmed" {
				t.Fatalf("%+v", s.Jobs)
			}
			var taken *TicketError
			job := testJob("again")
			if _, err := s.Reserve(&job, Request{}, testLimits, time.Now()); !errors.As(err, &taken) {
				t.Fatal(err)
			}
		})
	}
}

// oldStore is what an sb with one session per repository and account reads.
type oldStore struct {
	Jobs     []map[string]any          `json:"jobs"`
	Sessions map[string]map[string]any `json:"sessions,omitempty"`
}

func TestLoadOldState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloud-jobs.json")
	old := `{"jobs":[
{"id":"a","job_token":"ta","repo":"o/r","account":"claude/work","session_id":"session_1","turn":1,"next_turn":2,"state":"ok","replied_turn":1,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:01Z"},
{"id":"b","job_token":"tb","repo":"o/r","account":"claude/work","session_id":"session_1","turn":1,"next_turn":3,"state":"ok","replied_turn":1,"created_at":"2026-01-02T00:00:00Z","updated_at":"2026-01-02T00:00:01Z"}],
"sessions":{"o/r claude/work":{"repo":"o/r","account":"claude/work","session_id":"session_1","session_url":"u","title":"sb: o/r","jobs_sent":2}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	list := s.ListShared("", "", 0)
	if len(list) != 1 || list[0].Slot != 1 || list[0].Role != DefaultRole || list[0].Title != "sb: o/r" || s.Find("a").Role != DefaultRole {
		t.Fatalf("%+v", list)
	}
	// A turn reserved but not known sent may still be answered.
	if s.Find("a").Open() || !s.Find("b").Open() || s.Find("b").PendingTurn != 2 {
		t.Fatalf("%+v %+v", s.Find("a"), s.Find("b"))
	}
	if state, _ := s.SessionState(list[0]); state != SessionBusy {
		t.Fatal(state)
	}
	if err := Update(path, func(*Store) error { return nil }); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil || len(again.Jobs) != 2 || len(again.ListShared("", "", 1)) != 1 || again.Find("b").PendingTurn != 2 {
		t.Fatal(again, err)
	}
	// The older sb refuses the new file rather than rewrite it, even with no
	// session in it.
	for range 2 {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var older oldStore
		if err := json.Unmarshal(b, &older); err == nil {
			t.Fatal("an older sb would rewrite", string(b))
		}
		if err := Update(path, func(s *Store) error { s.ForgetShared("", "", 0); return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

// Unfinished jobs are never dropped by the cap, however old.
func TestStoreCapKeepsUnfinished(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloud-jobs.json")
	stamp := func(i int) time.Time { return time.Unix(int64(i), 0).UTC() }
	closed := stamp(1)
	if err := Update(path, func(s *Store) error {
		for i := range maxJobs + 60 {
			j := Job{ID: fmt.Sprint("open", i), Repo: "o/r", Turn: 1, NextTurn: 2, UpdatedAt: stamp(i)}
			switch {
			case i < 40: // the oldest are open
			case i == 40:
				j.ID, j.ClosedAt = "closed", &closed
			default:
				j.ID, j.RepliedTurn = fmt.Sprint("done", i), 1
			}
			s.Jobs = append(s.Jobs, j)
		}
		s.Jobs = append(s.Jobs, Job{ID: "last", Repo: "o/r", SessionID: "session_1", Turn: 1, RepliedTurn: 1, NextTurn: 2, UpdatedAt: stamp(-1)})
		s.Sessions = sessionList{{Repo: "o/r", Slot: 1, SessionID: "session_1"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, err := Load(path)
	if err != nil || len(s.Jobs) != maxJobs || s.Find("closed") != nil || s.Find("last") == nil {
		t.Fatal(len(s.Jobs), err)
	}
	for i := range 40 {
		if s.Find(fmt.Sprint("open", i)) == nil {
			t.Fatal("dropped", i)
		}
	}
	// More open jobs than the cap are all kept.
	if err := Update(path, func(s *Store) error {
		for i := range maxJobs + 10 {
			s.Jobs = append(s.Jobs, Job{ID: fmt.Sprint("more", i), Turn: 1, NextTurn: 2})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, _ = Load(path)
	if n := len(slices.DeleteFunc(s.Jobs, func(j Job) bool { return !strings.HasPrefix(j.ID, "more") && !strings.HasPrefix(j.ID, "open") })); n != maxJobs+50 {
		t.Fatal(n)
	}
}

// While a replacement is being created its slot already belongs to the new
// role, so no other launch takes the last session of the old one.
func TestStartingSessionCountsForItsNewRole(t *testing.T) {
	now := time.Now()
	s := &Store{}
	for i, id := range []string{"a", "b"} {
		s.Jobs = append(s.Jobs, Job{ID: id, Repo: "o/r", Account: "claude/work", Role: "build", SessionID: "session_" + id, Turn: 1, RepliedTurn: 1, Work: &Work{Pushed: true}})
		s.Sessions = append(s.Sessions, SharedSession{Repo: "o/r", Account: "claude/work", Slot: i + 1, Role: "build", SessionID: "session_" + id})
	}
	lim := Limits{PoolSize: 2, AccountLimit: 15, Quiet: time.Hour}
	reserve := func(id, role string) (Reservation, error) {
		job := Job{ID: id, Repo: "o/r", Account: "claude/work", Role: role, NextTurn: 2}
		return s.Reserve(&job, Request{}, lim, now)
	}
	if res, err := reserve("r1", "review"); err != nil || res.Replaces == nil {
		t.Fatal(res, err)
	}
	var full *FullError
	for _, role := range []string{"review", "test"} {
		if _, err := reserve("next-"+role, role); !errors.As(err, &full) {
			t.Fatal(role, err)
		}
	}
}
