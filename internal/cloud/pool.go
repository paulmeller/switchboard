package cloud

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// DefaultRole is the role of a job that names none.
const DefaultRole = "build"

// SharedSession is one pooled cloud session of a repository and account. It is
// stored apart from the jobs, so that forgetting it keeps them.
type SharedSession struct {
	Repo    string `json:"repo"`
	Account string `json:"account"`
	Slot    int    `json:"slot"`
	// Role is that of the session's first job.
	Role       string    `json:"role"`
	SessionID  string    `json:"session_id"`
	SessionURL string    `json:"session_url"`
	Title      string    `json:"title,omitempty"`
	JobsSent   int       `json:"jobs_sent"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsed   time.Time `json:"last_used"`
	// Pending is the job whose launch is creating a session for this slot.
	// SessionID is then empty, or the session it is to replace.
	Pending string `json:"pending,omitempty"`
	// Hook is the reply hook version this session's newest record showed.
	Hook   int       `json:"hook,omitempty"`
	HookAt time.Time `json:"hook_at,omitzero"`
}

// sessionList also reads the object that held one session per repository and
// account, whose sessions become slot 1.
type sessionList []SharedSession

func (l *sessionList) UnmarshalJSON(b []byte) error {
	var list []SharedSession
	if !bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		if err := json.Unmarshal(b, &list); err != nil {
			return err
		}
	} else {
		var old map[string]SharedSession
		if err := json.Unmarshal(b, &old); err != nil {
			return err
		}
		for _, v := range old {
			v.Slot, v.Role = 1, DefaultRole
			list = append(list, v)
		}
	}
	*l = list
	return nil
}

func sameSlot(v SharedSession, repo, account string) bool {
	return strings.EqualFold(v.Repo, repo) && v.Account == account
}

// ListShared returns the pooled sessions, ordered by repository, account and
// slot. An empty repo or account, or slot 0, matches all.
func (s *Store) ListShared(repo, account string, slot int) []SharedSession {
	out := []SharedSession{}
	for _, v := range s.Sessions {
		if (repo == "" || strings.EqualFold(v.Repo, repo)) && (account == "" || v.Account == account) && (slot == 0 || v.Slot == slot) {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, func(a, b SharedSession) int {
		if c := strings.Compare(strings.ToLower(a.Repo)+" "+a.Account, strings.ToLower(b.Repo)+" "+b.Account); c != 0 {
			return c
		}
		return a.Slot - b.Slot
	})
	return out
}

// ForgetShared drops the sessions ListShared would return, and returns them.
// Jobs are kept.
func (s *Store) ForgetShared(repo, account string, slot int) []SharedSession {
	out := s.ListShared(repo, account, slot)
	s.Sessions = slices.DeleteFunc(s.Sessions, func(v SharedSession) bool {
		return slices.ContainsFunc(out, func(o SharedSession) bool { return sameSlot(v, o.Repo, o.Account) && v.Slot == o.Slot })
	})
	return out
}

// TouchShared notes a message sent to session id of repo, if it is still
// pooled.
func (s *Store) TouchShared(repo, id string, now time.Time) {
	for i := range s.Sessions {
		if v := &s.Sessions[i]; id != "" && v.SessionID == id && strings.EqualFold(v.Repo, repo) {
			v.LastUsed = now
		}
	}
}

func inSession(j Job, v SharedSession) bool {
	return v.SessionID != "" && j.SessionID == v.SessionID && strings.EqualFold(j.Repo, v.Repo)
}

// lastJob is the job last sent into v.
func (s *Store) lastJob(v SharedSession) *Job {
	var last *Job
	for i := range s.Jobs {
		if j := &s.Jobs[i]; inSession(*j, v) && (last == nil || j.SentAt.After(last.SentAt)) {
			last = j
		}
	}
	return last
}

// The states of a pooled session. Only a free one takes a job by itself.
const (
	SessionStarting = "starting"
	SessionBusy     = "busy"
	SessionFree     = "free"
	// SessionUnpushed holds work that is not on a remote branch.
	SessionUnpushed = "unpushed"
	// SessionUnknown has finished its jobs, but did not report its checkout.
	SessionUnknown = "unknown"
)

// role is v's, or that of the job creating a session in its slot.
func (s *Store) role(v SharedSession) string {
	if i := s.job(v.Pending); v.Pending != "" && i >= 0 {
		return s.Jobs[i].Role
	}
	return v.Role
}

// roleSlots counts the slots of pool, indexes into Sessions, by role.
func (s *Store) roleSlots(pool []int) map[string]int {
	n := map[string]int{}
	for _, i := range pool {
		n[strings.ToLower(s.role(s.Sessions[i]))]++
	}
	return n
}

// SessionState says whether v can take a job, and returns the unfinished job
// holding it, if any, else its last one.
func (s *Store) SessionState(v SharedSession) (string, *Job) {
	for i := range s.Jobs {
		j := &s.Jobs[i]
		if v.Pending != "" && j.ID == v.Pending {
			return SessionStarting, j
		}
		if inSession(*j, v) && j.Open() {
			return SessionBusy, j
		}
	}
	last := s.lastJob(v)
	switch {
	case v.Pending != "":
		return SessionStarting, last
	// A closed job may still be running there.
	case last == nil || last.ClosedAt != nil || last.Work == nil:
		return SessionUnknown, last
	case !last.Work.Safe():
		return SessionUnpushed, last
	}
	return SessionFree, last
}

// Limits are the [cloud] settings.
type Limits struct {
	PoolSize, AccountLimit int
	Quiet                  time.Duration
}

// Request is what a launch asks of the pool.
type Request struct {
	Ticket, TakeOver string
	// NewSession wants a fresh session; ReuseUnknown allows one whose checkout
	// was not reported.
	NewSession, ReuseUnknown bool
}

// Reservation is the slot a launch holds.
type Reservation struct {
	Slot int
	// Reuse says the job goes into Session. Otherwise a session is created, and
	// Replaces is the pooled one it takes the place of, if any.
	Reuse    bool
	Session  SharedSession
	Replaces *SharedSession
	// TookOver are the jobs --take-over closed.
	TookOver []Job
}

// FullError means a limit leaves no room. Waitable says a finishing job could
// make room.
type FullError struct {
	Reason   string
	Waitable bool
}

func (e *FullError) Error() string { return e.Reason }

// TicketError means an unfinished job already has the ticket and role.
type TicketError struct{ Reason string }

func (e *TicketError) Error() string { return e.Reason }

// ticketHolders are the open jobs of repo with ticket and role, except skip.
func (s *Store) ticketHolders(repo, ticket, role, skip string) []*Job {
	var out []*Job
	for i := range s.Jobs {
		j := &s.Jobs[i]
		if ticket != "" && j.ID != skip && j.Open() && strings.EqualFold(j.Repo, repo) && strings.EqualFold(j.Ticket, ticket) && strings.EqualFold(j.Role, role) {
			out = append(out, j)
		}
	}
	return out
}

func ticketTaken(j *Job) error {
	where := j.SessionURL
	if where == "" {
		where = "session not known"
	}
	return &TicketError{fmt.Sprintf("ticket %s (%s) is already held by unfinished job %s on %s, %s; wait for it, sb cloud close %s, or rerun with --take-over REASON", j.Ticket, j.Role, j.ID, j.Account, where, j.ID)}
}

// accountRoom refuses when account has reached its limit of open jobs. Quiet
// ones do not count.
func (s *Store) accountRoom(account string, lim Limits, now time.Time) error {
	n := 0
	for _, j := range s.Jobs {
		if j.Account == account && j.Open() && !j.QuietSince(now, lim.Quiet) {
			n++
		}
	}
	if n >= lim.AccountLimit {
		return &FullError{fmt.Sprintf("%s has %d unfinished jobs, its limit (cloud.account_limit = %d)", account, n, lim.AccountLimit), true}
	}
	return nil
}

// Reserve takes a slot for job and records it, or says why there is none. It
// changes s only as a whole: call it inside Update and return its error.
func (s *Store) Reserve(job *Job, req Request, lim Limits, now time.Time) (Reservation, error) {
	var out Reservation
	holders := s.ticketHolders(job.Repo, job.Ticket, job.Role, "")
	if len(holders) > 0 && req.TakeOver == "" {
		return out, ticketTaken(holders[0])
	}
	for _, old := range holders {
		if old.Launch != "" {
			return out, &TicketError{"job " + old.ID + " is still being launched; try again shortly"}
		}
		s.close(old, "taken over by job "+job.ID+": "+req.TakeOver, now)
		old.TakenOverBy = job.ID
		job.TookOver = append(job.TookOver, old.ID)
		job.TakeOverReason = req.TakeOver
		out.TookOver = append(out.TookOver, *old)
	}
	if err := s.accountRoom(job.Account, lim, now); err != nil {
		return out, err
	}

	var pool, free, spare []int
	for i, v := range s.Sessions {
		if !sameSlot(v, job.Repo, job.Account) {
			continue
		}
		pool = append(pool, i)
		state, _ := s.SessionState(v)
		sameRole := strings.EqualFold(v.Role, job.Role)
		if sameRole && (state == SessionFree || req.ReuseUnknown && state == SessionUnknown) {
			free = append(free, i)
		}
		// Nothing known to be at risk: --new-session may take its place.
		if state == SessionFree || state == SessionUnknown {
			spare = append(spare, i)
		}
	}
	// A role with no session takes a free one from a role holding several, so
	// that filling the pool first does not starve it.
	var surplus []int
	if slots := s.roleSlots(pool); slots[strings.ToLower(job.Role)] == 0 {
		for _, i := range pool {
			if state, _ := s.SessionState(s.Sessions[i]); state == SessionFree && slots[strings.ToLower(s.role(s.Sessions[i]))] > 1 {
				surplus = append(surplus, i)
			}
		}
	}
	// replace has a new session created in the place of the one at i.
	replace := func(i int) {
		old := s.Sessions[i]
		out.Slot, out.Replaces = old.Slot, &old
		s.Sessions[i].Pending = job.ID
	}
	unusedLongest := func(a, b int) int { return s.Sessions[a].LastUsed.Compare(s.Sessions[b].LastUsed) }
	switch {
	case !req.NewSession && len(free) > 0:
		// The one used last: an idle session can be slow to start.
		i := slices.MaxFunc(free, func(a, b int) int { return s.Sessions[a].LastUsed.Compare(s.Sessions[b].LastUsed) })
		v := s.Sessions[i]
		out.Slot, out.Reuse, out.Session = v.Slot, true, v
		job.Reused, job.SessionHook = true, v.Hook
		job.SessionID, job.SessionURL, job.Title = v.SessionID, v.SessionURL, v.Title
	case len(pool) < lim.PoolSize:
		out.Slot = 1
		for slices.ContainsFunc(pool, func(i int) bool { return s.Sessions[i].Slot == out.Slot }) {
			out.Slot++
		}
		s.Sessions = append(s.Sessions, SharedSession{Repo: job.Repo, Account: job.Account, Slot: out.Slot, Role: job.Role, CreatedAt: now, LastUsed: now, Pending: job.ID})
	case req.NewSession && len(spare) > 0:
		// Its own role first, then free before unknown, then the longest unused.
		rank := func(i int) (r int) {
			if !strings.EqualFold(s.Sessions[i].Role, job.Role) {
				r = 2
			}
			if state, _ := s.SessionState(s.Sessions[i]); state != SessionFree {
				r++
			}
			return r
		}
		replace(slices.MinFunc(spare, func(a, b int) int {
			if d := rank(a) - rank(b); d != 0 {
				return d
			}
			return unusedLongest(a, b)
		}))
	case len(surplus) > 0:
		replace(slices.MinFunc(surplus, unusedLongest))
	default:
		return out, s.poolFull(job, pool, lim, req)
	}
	job.Launch, job.SentAt, job.PendingTurn = launchReserved, now, 1
	s.Add(*job)
	return out, nil
}

func (s *Store) poolFull(job *Job, pool []int, lim Limits, req Request) error {
	var held []string
	waitable := false
	slots := s.roleSlots(pool)
	none := slots[strings.ToLower(job.Role)] == 0
	oneEach := true
	for _, n := range slots {
		oneEach = oneEach && n == 1
	}
	for _, i := range pool {
		v := s.Sessions[i]
		state, j := s.SessionState(v)
		sameRole := strings.EqualFold(s.role(v), job.Role)
		// Once free, one of a role holding several goes to a role with none.
		yields := none && slots[strings.ToLower(s.role(v))] > 1
		text := fmt.Sprintf("slot %d %s %s", v.Slot, v.Role, state)
		switch state {
		case SessionBusy, SessionStarting:
			// Else a session of another role frees no slot for this one,
			// except that --new-session may then replace it.
			waitable = waitable || sameRole || yields || req.NewSession
			if j != nil {
				text += " (job " + j.ID + ")"
			}
		case SessionUnpushed:
			text = fmt.Sprintf("slot %d %s holds unpushed work", v.Slot, v.Role)
			if j != nil {
				text += fmt.Sprintf(" (have it pushed with sb cloud send %s, or forget it with sb cloud session --reset --slot %d)", j.ID, v.Slot)
			}
		case SessionUnknown:
			text = fmt.Sprintf("slot %d %s work state unknown", v.Slot, v.Role)
		}
		held = append(held, text)
	}
	reason := fmt.Sprintf("no %s session is free and the pool of %s on %s is full (cloud.pool_size = %d): %s", job.Role, job.Repo, job.Account, lim.PoolSize, strings.Join(held, ", "))
	advice := ""
	for _, i := range pool {
		switch state, _ := s.SessionState(s.Sessions[i]); state {
		case SessionUnknown:
			advice = "; a session reports its work state only with the current reply hook (sb cloud setup updates it, for new sessions): --reuse-unknown reuses one of the same role anyway, --new-session replaces one"
		case SessionFree:
			if advice == "" {
				advice = "; --new-session replaces a free one"
			}
		}
	}
	if none && oneEach && !req.NewSession {
		advice = "; each other role holds one slot, which sb does not take by itself: pass --new-session to replace a free one, raise cloud.pool_size, or forget one with sb cloud session --reset --slot N"
	}
	return &FullError{reason + advice + "; sb cloud session lists them", waitable}
}

// close abandons job and retires its session from the pool, so that nothing
// more is sent where it may still be running.
func (s *Store) close(j *Job, reason string, now time.Time) (retired []SharedSession) {
	t := now.UTC()
	j.ClosedAt, j.CloseReason, j.UpdatedAt = &t, reason, t
	s.Sessions = slices.DeleteFunc(s.Sessions, func(v SharedSession) bool {
		if inSession(*j, v) || v.Pending == j.ID {
			retired = append(retired, v)
			return true
		}
		return false
	})
	return retired
}

// Close abandons an unfinished job and returns the sessions retired with it.
func (s *Store) Close(id, reason string, now time.Time) (Job, []SharedSession, error) {
	j, err := s.Lookup(id)
	switch {
	case err != nil:
		return Job{}, nil, err
	case j.ClosedAt != nil:
		return *j, nil, errors.New("job " + j.ID + " is already closed")
	case !j.Unfinished():
		return *j, nil, errors.New("job " + j.ID + " has its reply; there is nothing to close")
	case j.Launch != "":
		return *j, nil, errors.New("job " + j.ID + " is still being launched; try again shortly")
	}
	retired := s.close(j, reason, now)
	return *j, retired, nil
}

// CheckSend refuses a follow-up that would put two unfinished jobs into one
// session, or reopen a finished job beyond a limit.
func (s *Store) CheckSend(j *Job, account string, lim Limits, now time.Time) error {
	switch {
	case j.ClosedAt != nil:
		return errors.New("job " + j.ID + " is closed; start a new job")
	case j.Launch != "":
		return errors.New("job " + j.ID + " is still being launched; try again shortly")
	case j.SessionID == "":
		return errors.New("the session of job " + j.ID + " is not known; check claude.ai/code")
	}
	for _, other := range s.Jobs {
		if other.ID == j.ID || other.SessionID != j.SessionID || !strings.EqualFold(other.Repo, j.Repo) || !other.Unfinished() {
			continue
		}
		if other.ClosedAt != nil {
			return errors.New("job " + other.ID + " was closed in the session of job " + j.ID + " and may still be running there; start a new job")
		}
		return &FullError{"the session of job " + j.ID + " is busy with unfinished job " + other.ID + ": wait for it, or start a new job", true}
	}
	if j.Unfinished() {
		return nil
	}
	if holders := s.ticketHolders(j.Repo, j.Ticket, j.Role, j.ID); len(holders) > 0 {
		return ticketTaken(holders[0])
	}
	return s.accountRoom(account, lim, now)
}

// The values of Job.Launch.
const (
	launchReserved = "reserved"
	launchSending  = "sending"
)

func (s *Store) job(id string) int {
	return slices.IndexFunc(s.Jobs, func(j Job) bool { return j.ID == id })
}

// Sending notes that claude is about to be run for job id, so that a crash from
// here on leaves the job, its delivery unknown.
func (s *Store) Sending(id string) error {
	i := s.job(id)
	if i < 0 {
		return errors.New("the job is no longer tracked")
	}
	s.Jobs[i].Launch = launchSending
	return nil
}

// Fallback turns the reuse of a session that did not take job id's message into
// the creation of one in its place.
func (s *Store) Fallback(id string) {
	i := s.job(id)
	if i < 0 {
		return
	}
	j := &s.Jobs[i]
	for k := range s.Sessions {
		if inSession(*j, s.Sessions[k]) {
			s.Sessions[k].Pending = id
		}
	}
	j.SessionID, j.SessionURL, j.Title, j.Reused, j.SessionHook = "", "", "", false, 0
}

// Delivered records that job id's first turn reached session id. created says
// the session is new and takes the job's place in the pool.
func (s *Store) Delivered(job Job, created bool, now time.Time) Job {
	i := s.job(job.ID)
	if i < 0 {
		s.Add(job)
		i = len(s.Jobs) - 1
	}
	j := &s.Jobs[i]
	j.Launch, j.Turn, j.PendingTurn = "", max(j.Turn, 1), 0
	j.SessionID, j.SessionURL, j.Title = job.SessionID, job.SessionURL, job.Title
	j.UpdatedAt = now
	j.Refresh()
	for k := range s.Sessions {
		v := &s.Sessions[k]
		switch {
		case created && v.Pending == j.ID:
			*v = SharedSession{Repo: v.Repo, Account: v.Account, Slot: v.Slot, Role: j.Role, SessionID: j.SessionID, SessionURL: j.SessionURL, Title: j.Title, JobsSent: 1, CreatedAt: now, LastUsed: now}
		case !created && inSession(*j, *v):
			v.JobsSent++
			v.LastUsed = now
		}
	}
	return *j
}

// unpend gives up the slot job id was creating a session for.
func (s *Store) unpend(id string) {
	s.Sessions = slices.DeleteFunc(s.Sessions, func(v SharedSession) bool { return v.Pending == id && v.SessionID == "" })
	for i := range s.Sessions {
		if s.Sessions[i].Pending == id {
			s.Sessions[i].Pending = ""
		}
	}
}

// Drop forgets a job whose message certainly did not arrive.
func (s *Store) Drop(id string) {
	s.unpend(id)
	if i := s.job(id); i >= 0 {
		s.Jobs = slices.Delete(s.Jobs, i, i+1)
	}
}

// Unconfirmed keeps a job whose message may have arrived, so that no second one
// is started for it, and frees the slot it was creating a session for.
func (s *Store) Unconfirmed(id string, now time.Time) Job {
	s.unpend(id)
	i := s.job(id)
	if i < 0 {
		return Job{}
	}
	j := &s.Jobs[i]
	j.Launch, j.UpdatedAt = "", now
	j.Refresh()
	j.Summary = "delivery of turn 1 unconfirmed"
	return *j
}

// reap resolves the launches whose sb process is gone, and returns their ids.
func (s *Store) reap(path string) []string {
	var ids, sending []string
	for _, j := range s.Jobs {
		if j.Launch == "" || !launchGone(path, j.ID) {
			continue
		}
		ids = append(ids, j.ID)
		if j.Launch == launchSending {
			sending = append(sending, j.ID)
		}
	}
	for _, id := range ids {
		if slices.Contains(sending, id) {
			s.Unconfirmed(id, time.Now().UTC())
		} else {
			s.Drop(id)
		}
	}
	return ids
}

func launchLock(path, id string) string {
	sum := sha256.Sum256([]byte(id))
	return path + ".launch-" + hex.EncodeToString(sum[:8])
}

// HoldLaunch marks the launch of job id as alive for as long as the lock is
// held: the kernel drops it when the process ends, however it ends. Take it
// inside the Update that reserves, and release it after the one that ends the
// launch.
func HoldLaunch(path, id string) (func(), error) {
	name := launchLock(path, id)
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil || syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		if err == nil {
			_ = f.Close()
		}
		return nil, errors.New("cannot lock the cloud launch")
	}
	return func() {
		_ = os.Remove(name)
		_ = f.Close()
	}, nil
}

// launchGone reports that no process holds the launch lock of job id.
func launchGone(path, id string) bool {
	f, err := os.Open(launchLock(path, id))
	if err != nil {
		return os.IsNotExist(err)
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil
}
