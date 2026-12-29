package cmd

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/decision"
	"switchboard/internal/jobs"
	"switchboard/internal/provider"
	"switchboard/internal/rex"
)

// RexCmd is the Kong source of truth for `sb rex`.
type RexCmd struct {
	Run struct {
		WebhookFlags
		Repo       string        `required:"" help:"Repo slug (lowercase, [a-z0-9-]); names the one Rex session."`
		Job        string        `required:"" help:"Job name, the Rex window label ([a-z0-9._-]; home is reserved)."`
		Cwd        string        `help:"Working directory for the window (default: current directory)."`
		Stdin      string        `help:"Redirect this file into the command's stdin."`
		Detach     bool          `help:"Return right after launch; sb rex reap settles it later."`
		KeepFailed time.Duration `help:"Close failed windows older than this during the pre-run reap." default:"24h"`
		Cmd        []string      `arg:"" optional:"" passthrough:"" sep:"none" help:"Command after --: one argument is a shell snippet, several are quoted."`
	} `cmd:"" help:"Run a command as a named window in the repo's Rex session; tee to the job log."`
	Reap struct {
		WebhookFlags
		FailedTTL time.Duration `help:"Close failed windows older than this." default:"24h"`
	} `cmd:"" help:"Settle running jobs, close ok windows and expired failed windows."`
	Ls struct {
		Repo string `help:"Only this repo slug."`
	} `cmd:"" help:"List tracked repo sessions and jobs (read-only)."`
	Close struct {
		Repo  string `required:"" help:"Repo slug."`
		Job   string `required:"" help:"Job name."`
		Force bool   `help:"Allow closing a running job."`
	} `cmd:"" help:"Close one job window by recorded ID; never the session or home."`
	Fold struct {
		Repo         string `required:"" help:"Destination repo slug."`
		From         string `required:"" help:"Old-style session label or full session ID."`
		As           string `required:"" help:"Job name for the moved window (NAME-2, NAME-3 for more)."`
		AllowRunning bool   `help:"Move windows whose command is still running."`
		KillSource   bool   `help:"Kill the source session once it has no windows."`
	} `cmd:"" help:"Move windows of an old session into the repo session."`
}

type exitErr struct {
	code int
	msg  string
}

func (e exitErr) Error() string { return e.msg }
func bad(format string, v ...any) error {
	return exitErr{2, fmt.Sprintf(format, v...)}
}

func (a *App) rexFail(err error) int {
	var e exitErr
	if errors.As(err, &e) {
		return a.fail(e.code, e.msg)
	}
	if errors.Is(err, rex.ErrAmbiguous) {
		return a.fail(1, err.Error())
	}
	return a.fail(1, err.Error())
}

type rexCtx struct {
	hook    config.Webhook
	api     rex.API
	st      rex.Store
	logRoot string
	server  string // empty when unset
}

const rexUnset = "<unset>"

const rexNoServer = "no Rex server configured; set SB_REX_SERVER or [rex] server in the sb config"

// rexCtx resolves settings: env > [rex] config > built-in default (state and
// log root only; there is deliberately no default server).
func (a *App) rexCtx(c CLI, load func(CLI) (config.Config, error)) (rexCtx, error) {
	conf, err := load(c)
	if err != nil {
		return rexCtx{}, bad("%s", err.Error())
	}
	pick := func(env, cfg, def string) string {
		switch {
		case a.value(env) != "":
			return a.value(env)
		case cfg != "":
			return provider.ExpandHome(cfg, a.Home)
		}
		return def
	}
	server := pick("SB_REX_SERVER", conf.Rex.Server, "")
	bin := a.value("SB_REX_BIN")
	if bin == "" {
		bin = "rex"
	}
	path := pick("SB_REX_STATE", conf.Rex.State, filepath.Join(a.Home, ".local", "state", "switchboard", "rex-sessions.json"))
	root := pick("SB_REX_LOG_ROOT", conf.Rex.LogRoot, filepath.Join(a.Home, "rex-logs"))
	hook := conf.Webhook
	flags := c.Rex.Run.WebhookFlags
	if flags.WebhookSecretEnv == "" {
		flags = c.Rex.Reap.WebhookFlags
	}
	hook.SecretEnv = cmp.Or(flags.WebhookSecretEnv, hook.SecretEnv)
	return rexCtx{hook: conf.Webhook, api: rex.Client{Bin: bin, Server: server, Env: a.childEnv(hook)}, st: rex.Store{Path: path, Server: server}, logRoot: root, server: server}, nil
}

func (a *App) rex(c CLI, sub []string) int {
	if len(sub) == 0 {
		return a.fail(2, "rex needs a subcommand; use sb rex --help")
	}
	load := a.loadUnpinnedConfig
	if sub[0] == "run" {
		load = a.loadPinnedConfig // a launch
	}
	x, err := a.rexCtx(c, load)
	if err != nil {
		return a.rexFail(err)
	}
	if x.server == "" && !c.DryRun && sub[0] != "ls" {
		return a.fail(2, rexNoServer)
	}
	switch sub[0] {
	case "run":
		return a.rexRun(c, x)
	case "reap":
		if err := a.configureWebhook(&x.hook, c.Rex.Reap.WebhookFlags); err != nil {
			return a.fail(2, err.Error())
		}
		if c.DryRun {
			return a.emit(c, map[string]any{"dry_run": true, "server": a.shownServer(x)}, []string{"would reap tracked jobs on " + a.shownServer(x)})
		}
		var acts []reapAction
		if acts, err = a.reap(x, c.Rex.Reap.FailedTTL, time.Now()); err == nil {
			lines := []string{}
			for _, r := range acts {
				lines = append(lines, r.Repo+"\t"+r.Job+"\t"+r.Action)
			}
			return a.emit(c, map[string]any{"reaped": acts}, lines)
		}
	case "ls":
		return a.rexLs(c, x)
	case "close":
		return a.rexClose(c, x)
	case "fold":
		return a.rexFold(c, x)
	}
	if err != nil {
		return a.rexFail(err)
	}
	return a.fail(2, "unknown rex subcommand")
}

func (a *App) shownServer(x rexCtx) string {
	if x.server == "" {
		return rexUnset
	}
	return x.server
}

func clampExit(code int) int {
	if code <= 0 || code > 125 {
		return 125
	}
	return code
}

func now3339(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (a *App) rexRun(c CLI, x rexCtx) int {
	r := c.Rex.Run
	if err := a.configureWebhook(&x.hook, r.WebhookFlags); err != nil {
		return a.fail(2, err.Error())
	}
	argv := r.Cmd
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	switch {
	case !rex.ValidSlug(r.Repo):
		return a.fail(2, "invalid --repo; use lowercase letters, digits and hyphens")
	case !rex.ValidJob(r.Job):
		return a.fail(2, "invalid --job; use [a-z0-9._-] starting alphanumeric (home is reserved)")
	case len(argv) == 0 || (len(argv) == 1 && strings.TrimSpace(argv[0]) == ""):
		return a.fail(2, "a command is required after --")
	}
	cwd := r.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cwd, _ = filepath.Abs(cwd)
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return a.fail(2, "--cwd is not a directory")
	}
	stdin := ""
	if r.Stdin != "" {
		stdin, _ = filepath.Abs(r.Stdin)
		f, err := os.Open(stdin)
		if err != nil {
			return a.fail(2, "--stdin file is not readable")
		}
		info, serr := f.Stat()
		f.Close()
		if serr != nil || info.IsDir() {
			return a.fail(2, "--stdin must be a readable file")
		}
	}
	if c.ClientRequestID != nil && !c.DryRun {
		return a.once(c, "rex", append([]string{r.Repo, r.Job, cwd, stdin, strconv.FormatBool(r.Detach)}, argv...), func(app *App) int {
			return app.launchRex(c, x, argv, cwd, stdin)
		})
	}
	return a.launchRex(c, x, argv, cwd, stdin)
}

func (a *App) launchRex(c CLI, x rexCtx, argv []string, cwd, stdin string) int {
	r := c.Rex.Run
	logDir := filepath.Join(x.logRoot, r.Repo)
	logPath := filepath.Join(logDir, r.Job+".log")
	start := time.Now()
	script := rex.Script(logDir, logPath, rex.Snippet(argv), stdin, start)
	winArgv := []string{"bash", "-lc", script}
	if c.DryRun {
		sid := ""
		if f, err := x.st.Load(); err == nil && f.Repos[r.Repo] != nil {
			sid = f.Repos[r.Repo].SessionID
		}
		return a.emit(c, map[string]any{"dry_run": true, "server": a.shownServer(x), "repo": r.Repo, "job": r.Job, "session_id": sid, "cwd": cwd, "log": logPath, "window_argv": winArgv},
			[]string{"would run window on " + a.shownServer(x) + " " + r.Repo + "/" + r.Job + "\tcwd=" + cwd + "\tlog=" + logPath, "bash -lc " + rex.Quote(script)})
	}
	_, _ = a.reap(x, r.KeepFailed, start) // best effort
	var sid, wid, bid string
	err := x.st.Update(func(f *rex.File) error {
		repo, err := rex.EnsureSession(x.api, f, r.Repo, cwd)
		if err != nil {
			return err
		}
		sid = repo.SessionID
		if old := repo.Jobs[r.Job]; old != nil {
			switch old.State {
			case "running":
				return bad("job already running: %s/%s", r.Repo, r.Job)
			case "failed", "needs_input":
				if ws, err := x.api.Windows(sid); err == nil {
					for _, w := range ws {
						if w.ID == old.WindowID {
							renamed := r.Job + "-failed-" + start.Format("150405")
							if err := x.api.RenameWindow(sid, old.WindowID, renamed); err != nil {
								return fmt.Errorf("cannot rename failed window: %w", err)
							}
							repo.Jobs[renamed] = old
							break
						}
					}
				}
			}
		}
		ref, err := x.api.NewWindow(sid, r.Job, cwd, winArgv)
		if err != nil {
			return fmt.Errorf("cannot launch window: %w", err)
		}
		wid, bid = ref.WindowID, ref.BlockID
		repo.Jobs[r.Job] = &rex.Job{WindowID: wid, BlockID: bid, Log: logPath, StartedAt: now3339(start), State: "running"}
		return nil
	})
	if err != nil {
		return a.rexFail(err)
	}
	doc := map[string]any{"repo": r.Repo, "job": r.Job, "session_id": sid, "window_id": wid, "block_id": bid, "log": logPath, "state": "running", "exit_code": nil}
	if c.ClientRequestID != nil {
		a.rexLaunch = doc
	}
	if r.Detach {
		a.logRexJob(c, r.Repo, r.Job, sid, wid, nil, nil, argv)
		return a.emit(c, doc, []string{r.Repo + "\t" + r.Job + "\t" + sid + "\t" + wid + "\t" + bid})
	}
	res, err := x.api.Wait(bid, 0)
	if err != nil || res.Status != rex.Exited {
		a.logRexJob(c, r.Repo, r.Job, sid, wid, nil, nil, argv)
		return a.fail(1, fmt.Sprintf("cannot wait for %s/%s; it stays running, run sb rex reap to settle it", r.Repo, r.Job))
	}
	finished := time.Now()
	if res.Code == 0 {
		if err := x.api.CloseWindow(sid, wid); err != nil && !errors.Is(err, rex.ErrNotFound) {
			fmt.Fprintln(a.Err, "sb: cannot close finished window; leaving it open")
		}
	}
	code, ms := res.Code, finished.Sub(start).Milliseconds()
	st := rexResult(code, logPath)
	var settled *rex.Job
	if err := x.st.Update(func(f *rex.File) error {
		repo := f.Repos[r.Repo]
		if repo == nil {
			return nil
		}
		j := repo.Jobs[r.Job]
		if j != nil && j.WindowID == wid && j.BlockID == bid && j.State == "running" {
			settled = j
			j.State, j.ExitCode, j.FinishedAt = st, &code, now3339(finished)
		}
		return nil
	}); err != nil {
		fmt.Fprintln(a.Err, "sb: "+err.Error())
	} else if settled != nil {
		a.notify(x.hook, "rex", jobs.Rex(r.Repo, r.Job, settled))
	}
	a.logRexJob(c, r.Repo, r.Job, sid, wid, &code, &ms, argv)
	fmt.Fprintf(a.Err, "sb rex: %s/%s exit %d (log: %s)\n", r.Repo, r.Job, code, logPath)
	doc["state"], doc["exit_code"] = st, code
	lines := []string{}
	if e := a.emit(c, doc, lines); e != 0 {
		return e
	}
	if code == 0 {
		return 0
	}
	return clampExit(code)
}

func (a *App) logRexJob(c CLI, repo, job, sid, wid string, code *int, ms *int64, argv []string) {
	if c.NoLog {
		return
	}
	conf, err := a.loadUnpinnedConfig(c)
	if err != nil || !conf.Log.Enabled {
		return
	}
	rec, err := decision.New("rex_job")
	if err == nil {
		h := sha256.New()
		for _, s := range argv {
			h.Write([]byte(s))
			h.Write([]byte{0})
		}
		rec.Family = "rex"
		err = decision.Append(decision.Path(a.Home, a.value("XDG_DATA_HOME")), conf.Log.MaxBytes, decision.RexJob{Record: rec, Repo: repo, Job: job, SessionID: sid, WindowID: wid, ExitCode: code, DurationMS: ms, ArgvSHA256: hex.EncodeToString(h.Sum(nil))})
	}
	if err != nil {
		fmt.Fprintln(a.Err, "sb: cannot append decision log")
	}
}

type reapAction struct {
	Repo     string `json:"repo"`
	Job      string `json:"job"`
	WindowID string `json:"window_id"`
	Action   string `json:"action"` // ok|failed|closed
	ExitCode *int   `json:"exit_code,omitempty"`
}

func sortedJobs(r *rex.Repo) []string {
	names := []string{}
	for n := range r.Jobs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func sortedRepos(f *rex.File) []string {
	names := []string{}
	for n := range f.Repos {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// reap only touches windows recorded in state; sessions and home never.
func (a *App) reap(x rexCtx, ttl time.Duration, now time.Time) ([]reapAction, error) {
	f, err := x.st.Load()
	if err != nil {
		return nil, err
	}
	acts := []reapAction{}
	for _, slug := range sortedRepos(f) {
		repo := f.Repos[slug]
		for _, name := range sortedJobs(repo) {
			j := repo.Jobs[name]
			act := reapAction{Repo: slug, Job: name, WindowID: j.WindowID}
			switch j.State {
			case "running":
				res, err := x.api.Wait(j.BlockID, time.Second)
				if err != nil || res.Status == rex.Running {
					continue
				}
				switch {
				case res.Status == rex.Gone:
					act.Action = "closed"
				case res.Code == 0:
					act.Action = "ok"
					_ = x.api.CloseWindow(repo.SessionID, j.WindowID)
				default:
					act.Action, act.ExitCode = rexResult(res.Code, j.Log), &res.Code
				}
				if res.Status == rex.Exited && res.Code == 0 {
					zero := 0
					act.ExitCode = &zero
				}
			case "failed", "needs_input":
				t, err := time.Parse(time.RFC3339, j.FinishedAt)
				if err != nil || now.Sub(t) <= ttl {
					continue
				}
				_ = x.api.CloseWindow(repo.SessionID, j.WindowID)
				act.Action = "closed"
			default:
				continue
			}
			acts = append(acts, act)
		}
	}
	if len(acts) == 0 {
		return acts, nil
	}
	before := f
	var notifications []jobs.Record
	err = x.st.Update(func(f *rex.File) error {
		for _, act := range acts {
			repo := f.Repos[act.Repo]
			if repo == nil || repo.Jobs[act.Job] == nil || repo.Jobs[act.Job].WindowID != act.WindowID {
				continue
			}
			j := repo.Jobs[act.Job]
			old := before.Repos[act.Repo].Jobs[act.Job]
			if j.State != old.State || j.BlockID != old.BlockID {
				continue
			}
			switch act.Action {
			case "closed":
				delete(repo.Jobs, act.Job)
			default:
				j.State, j.ExitCode, j.FinishedAt = act.Action, act.ExitCode, now3339(now)
				notifications = append(notifications, jobs.Rex(act.Repo, act.Job, j))
			}
		}
		return nil
	})
	if err == nil {
		for _, record := range notifications {
			a.notify(x.hook, "rex", record)
		}
	}
	return acts, err
}

func age(started string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, started)
	if err != nil {
		return "-"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *App) rexLs(c CLI, x rexCtx) int {
	f, err := x.st.Load()
	if err != nil {
		return a.fail(2, err.Error())
	}
	type row struct {
		Repo      string `json:"repo"`
		SessionID string `json:"session_id"`
		Job       string `json:"job"`
		WindowID  string `json:"window_id"`
		State     string `json:"state"`
		ExitCode  *int   `json:"exit_code"`
		Age       string `json:"age"`
		Log       string `json:"log"`
	}
	rows := []row{}
	now := time.Now()
	if x.server == "" {
		fmt.Fprintln(a.Err, "sb: "+rexNoServer+"; showing recorded state only")
	}
	for _, slug := range sortedRepos(f) {
		if c.Rex.Ls.Repo != "" && c.Rex.Ls.Repo != slug {
			continue
		}
		repo := f.Repos[slug]
		var live []rex.Window
		werr := errors.New("no server")
		if x.server != "" {
			live, werr = x.api.Windows(repo.SessionID)
		}
		have := map[string]bool{}
		for _, w := range live {
			have[w.ID] = true
		}
		if len(repo.Jobs) == 0 {
			rows = append(rows, row{Repo: slug, SessionID: repo.SessionID, Age: "-"})
		}
		for _, name := range sortedJobs(repo) {
			j := repo.Jobs[name]
			state := j.State
			if werr == nil && !have[j.WindowID] && (state == "running" || state == "failed" || state == "needs_input") {
				state = "gone"
			}
			rows = append(rows, row{slug, repo.SessionID, name, j.WindowID, state, j.ExitCode, age(j.StartedAt, now), j.Log})
		}
	}
	lines := []string{}
	if !c.Plain {
		lines = append(lines, "REPO\tSESSION\tJOB\tWINDOW\tSTATE\tEXIT\tAGE\tLOG")
	}
	for _, r := range rows {
		code := "-"
		if r.ExitCode != nil {
			code = fmt.Sprint(*r.ExitCode)
		}
		lines = append(lines, strings.Join([]string{r.Repo, r.SessionID, dash(r.Job), dash(r.WindowID), dash(r.State), code, r.Age, dash(r.Log)}, "\t"))
	}
	return a.emit(c, map[string]any{"server": x.server, "rows": rows}, lines)
}

func (a *App) rexClose(c CLI, x rexCtx) int {
	r := c.Rex.Close
	if !rex.ValidSlug(r.Repo) || !rex.ValidJob(r.Job) {
		return a.fail(2, "invalid --repo or --job")
	}
	if c.DryRun {
		return a.emit(c, map[string]any{"dry_run": true, "server": a.shownServer(x), "repo": r.Repo, "job": r.Job}, []string{"would close " + r.Repo + "/" + r.Job})
	}
	var wid string
	err := x.st.Update(func(f *rex.File) error {
		repo := f.Repos[r.Repo]
		if repo == nil || repo.Jobs[r.Job] == nil {
			return bad("unknown job %s/%s", r.Repo, r.Job)
		}
		j := repo.Jobs[r.Job]
		if j.State == "running" && !r.Force {
			return bad("job is running; use --force to close it")
		}
		if err := x.api.CloseWindow(repo.SessionID, j.WindowID); err != nil && !errors.Is(err, rex.ErrNotFound) {
			return fmt.Errorf("cannot close window: %w", err)
		}
		wid = j.WindowID
		delete(repo.Jobs, r.Job)
		return nil
	})
	if err != nil {
		return a.rexFail(err)
	}
	return a.emit(c, map[string]any{"repo": r.Repo, "job": r.Job, "window_id": wid, "state": "closed"}, []string{r.Repo + "\t" + r.Job + "\t" + wid + "\tclosed"})
}

func (a *App) rexFold(c CLI, x rexCtx) int {
	r := c.Rex.Fold
	if !rex.ValidSlug(r.Repo) || !rex.ValidJob(r.As) || r.From == "" {
		return a.fail(2, "invalid --repo, --as or --from")
	}
	if c.DryRun {
		return a.emit(c, map[string]any{"dry_run": true, "server": a.shownServer(x), "repo": r.Repo, "from": r.From, "as": r.As}, []string{"would fold " + r.From + " into " + r.Repo + " as " + r.As})
	}
	type moved struct {
		Name     string `json:"job"`
		WindowID string `json:"window_id"`
		State    string `json:"state"`
	}
	var out []moved
	killed := false
	var late error // failure after some windows moved; state is still saved
	err := x.st.Update(func(f *rex.File) error {
		cwd, _ := os.Getwd()
		repo, err := rex.EnsureSession(x.api, f, r.Repo, cwd)
		if err != nil {
			return err
		}
		live, err := x.api.Sessions()
		if err != nil {
			return err
		}
		var src []rex.Session
		for _, s := range live {
			if s.ID == r.From || (!strings.HasPrefix(r.From, "session:") && s.Label == r.From) {
				src = append(src, s)
			}
		}
		if len(src) == 0 {
			return bad("no rex session matches --from")
		}
		if len(src) > 1 {
			return bad("--from label matches several sessions; pass a full session ID")
		}
		sid := src[0].ID
		if sid == repo.SessionID {
			return bad("--from is the destination session")
		}
		wins, err := x.api.Windows(sid)
		if err != nil {
			return err
		}
		blocks, err := x.api.Blocks(sid)
		if err != nil {
			return err
		}
		blockOf := map[string]string{}
		for _, b := range blocks {
			if blockOf[b.WindowID] == "" {
				blockOf[b.WindowID] = b.ID
			}
		}
		type plan struct {
			win  rex.Window
			name string
			res  rex.WaitResult
		}
		plans := []plan{}
		for i, w := range wins {
			name := r.As
			if i > 0 {
				name = fmt.Sprintf("%s-%d", r.As, i+1)
			}
			p := plan{win: w, name: name, res: rex.WaitResult{Status: rex.Gone}}
			if b := blockOf[w.ID]; b != "" {
				if p.res, err = x.api.Wait(b, time.Second); err != nil {
					return err
				}
			}
			if p.res.Status == rex.Running && !r.AllowRunning {
				return bad("window %q is still running; use --allow-running", w.Label)
			}
			if old := repo.Jobs[name]; old != nil && old.State == "running" {
				return bad("job already running: %s/%s", r.Repo, name)
			}
			plans = append(plans, p)
		}
		for _, p := range plans {
			if late = x.api.MoveWindow(sid, p.win.ID, repo.SessionID); late != nil {
				late = fmt.Errorf("cannot move window: %w", late)
				break
			}
			if late = x.api.RenameWindow(repo.SessionID, p.win.ID, p.name); late != nil {
				late = fmt.Errorf("moved but cannot rename window: %w", late)
			}
			j := &rex.Job{WindowID: p.win.ID, BlockID: blockOf[p.win.ID], StartedAt: now3339(time.Now()), State: "running"}
			if p.res.Status == rex.Exited {
				code := p.res.Code
				j.ExitCode, j.FinishedAt, j.State = &code, now3339(time.Now()), "ok"
				if code != 0 {
					j.State = "failed"
				}
			}
			repo.Jobs[p.name] = j
			out = append(out, moved{p.name, p.win.ID, j.State})
			if late != nil {
				break
			}
		}
		if late == nil && r.KillSource {
			left, err := x.api.Windows(sid)
			switch {
			case err != nil:
				late = err
			case len(left) != 0:
				late = fmt.Errorf("source session still has %d windows; not killed", len(left))
			default:
				if late = x.api.KillSession(sid); late == nil {
					killed = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return a.rexFail(err)
	}
	lines := []string{}
	for _, m := range out {
		lines = append(lines, r.Repo+"\t"+m.Name+"\t"+m.WindowID+"\t"+m.State)
	}
	if e := a.emit(c, map[string]any{"repo": r.Repo, "moved": out, "source_killed": killed}, lines); e != 0 {
		return e
	}
	if late != nil {
		return a.rexFail(late)
	}
	return 0
}

// Rex appends to a shared log. Only inspect the current run's bounded tail.
func rexResult(code int, path string) string {
	if code == 0 {
		return "ok"
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "failed"
	}
	f, err := os.Open(path)
	if err != nil {
		return "failed"
	}
	defer f.Close()
	buf := make([]byte, min(info.Size(), 16384))
	n, _ := f.ReadAt(buf, info.Size()-int64(len(buf)))
	tail := buf[:n]
	if i := bytes.LastIndex(tail, []byte("=== run ")); i >= 0 {
		tail = tail[i:]
	}
	return jobs.Outcome(code, tail)
}
