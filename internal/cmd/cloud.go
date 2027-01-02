package cmd

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"switchboard/internal/cloud"
	"switchboard/internal/config"
	"switchboard/internal/decision"
	"switchboard/internal/provider"
)

// CloudCmd is the Kong source of truth for `sb cloud`.
type CloudCmd struct {
	Claude struct {
		Profile string `arg:"" optional:"" help:"Configured Claude profile to pin (default: balance)."`
		CWD     string `name:"cwd" help:"Directory inside the git repository (default: current)."`
		Repo    string `help:"GitHub OWNER/NAME (default: from the origin remote)."`
		CloudPrompt
		Trust        bool          `help:"Answer Claude's folder-trust prompt with yes; only at the repository root."`
		Role         *string       `help:"Kind of work, such as build (default), review or test. A session only takes jobs of one role."`
		Ticket       *string       `help:"Ticket key, such as INB-92: refuse if an unfinished job of this repository has the same ticket and role."`
		TakeOver     *string       `name:"take-over" placeholder:"REASON" help:"With --ticket: close the job holding it (its cloud session is not stopped) and record why."`
		NewSession   bool          `name:"new-session" help:"Start a fresh cloud session, within the same limits; a full pool gives up an unused one."`
		ReuseUnknown bool          `name:"reuse-unknown" help:"Also reuse a session that did not report whether its work is pushed (older reply hook)."`
		WaitSlot     time.Duration `name:"wait-slot" help:"When the pool or account is full, wait this long for a slot (at most 24h)."`
		CloudWait
	} `cmd:"" help:"Start a cloud job in a pooled Claude Code cloud session. Example: sb cloud claude --prompt 'fix the tests' --ticket INB-92 --wait-slot 30m"`
	Send struct {
		ID string `arg:"" help:"sb job id, job token, or a Claude session id that only one job has."`
		CloudPrompt
		CloudWait
	} `cmd:"" help:"Send a follow-up turn to a cloud session."`
	Session struct {
		CWD   string `name:"cwd" help:"Only the repository of this directory."`
		Repo  string `help:"Only this GitHub OWNER/NAME."`
		Reset bool   `help:"Forget the pooled sessions, so that new jobs start fresh ones. Nothing is archived or deleted."`
		Slot  int    `help:"Only this pool slot."`
	} `cmd:"" help:"Show or forget the pooled cloud sessions of each repository and account (--account narrows)."`
	Close struct {
		ID     string `arg:"" help:"sb job id, job token, or a Claude session id that only one job has."`
		Reason string `help:"Why, recorded on the job."`
	} `cmd:"" help:"Abandon an unfinished job here and drop its session from the pool. The cloud session is NOT stopped."`
	Poll struct {
		Repo       string        `help:"Only this GitHub OWNER/NAME."`
		Job        string        `help:"Only this job (sb job id, job token, or a Claude session id that only one job has)."`
		Watch      bool          `help:"Keep polling until --timeout, or until --job's latest turn is answered."`
		Interval   time.Duration `help:"Time between --watch polls (at least 1s)." default:"5s"`
		MaxBackoff time.Duration `help:"Longest --watch wait while nothing changes." default:"60s"`
		Timeout    time.Duration `help:"Longest --watch run (at most 24h)." default:"5m"`
	} `cmd:"" help:"Collect replies from each repository's replies branch."`
	Clean struct {
		CWD  string `name:"cwd" help:"Directory inside the git repository (default: current)."`
		Repo string `help:"GitHub OWNER/NAME (default: from the origin remote)."`
	} `cmd:"" help:"Prune old replies from the replies branch, keeping each job's latest. Cloud sessions are not archived or deleted."`
	Setup struct {
		CWD              string `name:"cwd" help:"Directory inside the git repository (default: current)."`
		Repo             string `help:"GitHub OWNER/NAME (default: from the origin remote)."`
		PR               bool   `name:"pr" help:"Commit on a branch and open a pull request with gh."`
		Branch           string `help:"Branch for the commit (default: current; chore/sb-cloud-hooks with --pr)."`
		WebhookURL       string `name:"webhook-url" help:"Also create a GitHub push webhook to this HTTP(S) URL."`
		WebhookSecretEnv string `help:"Name of the environment variable holding the webhook secret (default SB_CLOUD_WEBHOOK_SECRET)."`
	} `cmd:"" help:"Install, commit and push the reply hook in a repository."`
}

// CloudPrompt takes exactly one prompt source.
type CloudPrompt struct {
	Prompt     *string `help:"Prompt text."`
	PromptFile *string `name:"prompt-file" help:"File holding the prompt, or - for stdin."`
}

// CloudWait optionally blocks until the sent turn is answered.
type CloudWait struct {
	Wait         bool          `help:"Wait for the turn's reply."`
	Timeout      time.Duration `help:"Longest --wait (at most 24h)." default:"5m"`
	PollInterval time.Duration `help:"Time between --wait polls (at least 1s)." default:"5s"`
}

const (
	cloudCreateTimeout = 90 * time.Second
	cloudSendTimeout   = 60 * time.Second
	cloudMaxBackoff    = time.Minute
	cloudWebhookEnv    = "SB_CLOUD_WEBHOOK_SECRET"
	cloudCleanTimeout  = 5 * time.Minute
	cloudResetNote     = "The old cloud session is not archived or deleted: it is left for you to archive in the Claude app."
	cloudSessionsNote  = "Cloud sessions are not archived or deleted (the claude CLI cannot): archive them by hand in the Claude app."
	cloudCloseNote     = "Closed here only: sb cannot stop a cloud session, which may still be running and could still push. Its session is dropped from the pool and gets no new job; check it and archive it in the Claude app."
	cloudIdleNote      = "idle: no unfinished sb job for a while. That does not prove the work was pushed: check a session in the Claude app before archiving it there (sb cannot archive)."

	// cloudRefreshTimeout bounds the poll made before a slot is chosen.
	cloudRefreshTimeout = 30 * time.Second

	exitCloudFull   = 4
	exitCloudTicket = 5
)

// cloudCode is the exit code of a refusal or failure from the pool.
func cloudCode(err error, other int) int {
	var full *cloud.FullError
	var taken *cloud.TicketError
	switch {
	case errors.As(err, &full):
		return exitCloudFull
	case errors.As(err, &taken):
		return exitCloudTicket
	}
	return other
}

func cloudLimits(c config.Cloud) cloud.Limits {
	return cloud.Limits{PoolSize: c.PoolSize, AccountLimit: c.AccountLimit, Quiet: c.Quiet()}
}

// quietAfter is cloud.quiet_after, or its default when the config is unusable.
func (a *App) quietAfter(c CLI) time.Duration {
	if conf, err := a.loadConfig(c); err == nil {
		return conf.Cloud.Quiet()
	}
	return config.DefaultCloud.Quiet()
}

// cloudRefresh polls once the repositories where account, or repo, has
// unfinished jobs, so that answered ones free their sessions and slots, and
// repo when account has pooled sessions there, whose latest report may have
// changed. A failure is reported and leaves the stored states.
func (a *App) cloudRefresh(ctx context.Context, env []string, account, repo string) {
	store, err := cloud.Load(a.cloudPath())
	if err != nil {
		return
	}
	var repos []string
	if len(store.ListShared(repo, account, 0)) > 0 {
		repos = []string{repo}
	}
	for _, j := range store.Jobs {
		if j.Open() && (j.Account == account || strings.EqualFold(j.Repo, repo)) && cloud.ValidRepo(j.Repo) &&
			!slices.ContainsFunc(repos, func(v string) bool { return strings.EqualFold(v, j.Repo) }) {
			repos = append(repos, j.Repo)
		}
	}
	if len(repos) == 0 {
		return
	}
	gh, err := a.github(env)
	if err == nil {
		bounded, cancel := context.WithTimeout(ctx, cloudRefreshTimeout)
		defer cancel()
		_, err = a.watchReplies(bounded, gh, repos, time.Second, time.Second, nil)
	}
	if err != nil {
		a.diagnostic("cannot refresh job states: " + err.Error())
	}
}

// cloudName checks a --role or --ticket value.
func cloudName(flag, value string, limit int) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > limit || terminalSafe(value) != value {
		return "", fmt.Errorf("%s must be 1..%d printable characters", flag, limit)
	}
	return value, nil
}

func (a *App) cloudPath() string {
	return cmp.Or(a.value("SB_CLOUD_STATE"), filepath.Join(a.stateDir(), "cloud-jobs.json"))
}

func (a *App) cloudCommand(c CLI, sub string, accountFlag bool) int {
	switch sub {
	case "claude":
		return a.cloudClaude(c, accountFlag)
	case "send":
		return a.cloudSend(c, accountFlag)
	case "session":
		return a.cloudSession(c, accountFlag)
	case "close":
		return a.cloudClose(c)
	case "poll":
		return a.cloudPoll(c)
	case "clean":
		return a.cloudClean(c)
	case "setup":
		return a.cloudSetup(c)
	}
	return a.fail(2, "cloud needs a subcommand; use sb cloud --help")
}

// cloudEnv keeps sb's webhook settings and signing keys from child processes.
func (a *App) cloudEnv(w config.Webhook, secretEnv string) []string {
	return slices.DeleteFunc(a.childEnv(w), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == cloudWebhookEnv || key == secretEnv
	})
}

func (a *App) github(env []string) (cloud.GitHub, error) {
	token := cmp.Or(a.value("GH_TOKEN"), a.value("GITHUB_TOKEN"))
	if a.GitHubURL != "" || token != "" {
		return cloud.HTTPGitHub{BaseURL: a.GitHubURL, Token: token}, nil
	}
	path, err := exec.LookPath("gh")
	if err != nil {
		return nil, errors.New("GitHub access needs GH_TOKEN, GITHUB_TOKEN or the gh CLI")
	}
	return cloud.CLIGitHub{Path: path, Env: env}, nil
}

func (a *App) cloudPrompt(p CloudPrompt) (string, error) {
	switch {
	case (p.Prompt == nil) == (p.PromptFile == nil):
		return "", errors.New("pass exactly one of --prompt or --prompt-file")
	case p.Prompt != nil:
		return readPromptText(strings.NewReader(*p.Prompt))
	}
	return a.readPrompt(*p.PromptFile)
}

// markedPrompt appends the job marker and checks the argument size limit.
func markedPrompt(prompt, token string, turn int) (string, error) {
	full := cloud.Mark(prompt, token, turn)
	if len(full) > provider.MaxPromptArg {
		return "", errors.New("claude takes a cloud prompt as an argument, which is limited to 100 KiB")
	}
	return full, nil
}

func checkWait(w CloudWait) error {
	if w.Wait && (w.Timeout <= 0 || w.Timeout > 24*time.Hour || w.PollInterval < time.Second) {
		return errors.New("--timeout must be in (0, 24h] and --poll-interval at least 1s")
	}
	return nil
}

func cloudCwd(dir string) (string, error) {
	abs, err := filepath.Abs(cmp.Or(dir, "."))
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if info, statErr := os.Stat(abs); err != nil || statErr != nil || !info.IsDir() {
		return "", errors.New("--cwd must be an existing directory")
	}
	return abs, nil
}

// cloudPin resolves the profile argument and --account.
func cloudPin(c CLI, reg provider.Registry, profile string, accountFlag bool) (string, error) {
	pin := ""
	if profile != "" {
		if _, ok := reg.Lookup(provider.Account{Tool: "claude", Profile: profile}); !ok {
			return "", errors.New("unknown profile for claude")
		}
		pin = "claude/" + profile
	}
	if !accountFlag {
		return pin, nil
	}
	account, err := reg.Parse(c.Account)
	if err != nil || account.Tool != "claude" {
		return "", errors.New("--account must name a configured claude account")
	}
	if pin != "" && pin != account.ID() {
		return "", errors.New("choose either a profile or --account")
	}
	return account.ID(), nil
}

func (a *App) cloudRequest(c CLI) (role, ticket string, req cloud.Request, err error) {
	q := c.Cloud.Claude
	role = cloud.DefaultRole
	if q.Role != nil {
		if role, err = cloudName("--role", *q.Role, 32); err != nil {
			return
		}
		role = strings.ToLower(role)
	}
	if q.Ticket != nil {
		if ticket, err = cloudName("--ticket", *q.Ticket, 100); err != nil {
			return
		}
	}
	req = cloud.Request{NewSession: q.NewSession, ReuseUnknown: q.ReuseUnknown}
	if q.TakeOver != nil {
		if req.TakeOver, err = cloudName("--take-over", *q.TakeOver, 200); err == nil && ticket == "" {
			err = errors.New("--take-over needs --ticket")
		}
	}
	if q.WaitSlot < 0 || q.WaitSlot > 24*time.Hour || q.WaitSlot > 0 && q.PollInterval < time.Second {
		err = errors.New("--wait-slot must be in (0, 24h] and --poll-interval at least 1s")
	}
	return
}

func (a *App) cloudClaude(c CLI, accountFlag bool) int {
	q := c.Cloud.Claude
	if err := checkWait(q.CloudWait); err != nil {
		return a.fail(2, err.Error())
	}
	role, ticket, req, err := a.cloudRequest(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	pin, err := cloudPin(c, conf.Registry, q.Profile, accountFlag)
	if err != nil {
		return a.fail(2, err.Error())
	}
	cwd, err := cloudCwd(q.CWD)
	if err != nil {
		return a.fail(2, err.Error())
	}
	env := a.cloudEnv(conf.Webhook, "")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	git := cloud.Git{Dir: cwd, Env: env}
	root, err := git.Root(ctx)
	if err != nil {
		return a.fail(2, err.Error())
	}
	repo, err := git.Repo(ctx, q.Repo)
	if err != nil {
		return a.fail(2, err.Error())
	}
	prompt, err := a.cloudPrompt(q.CloudPrompt)
	if err != nil {
		return a.fail(2, err.Error())
	}
	token := cloud.NewToken()
	full, err := markedPrompt(prompt, token, 1)
	if err != nil {
		return a.fail(2, err.Error())
	}
	var gh cloud.GitHub
	if (q.Wait || q.WaitSlot > 0) && !c.DryRun {
		if gh, err = a.github(env); err != nil {
			return a.fail(2, err.Error())
		}
	}
	conf.Pin, conf.StopAt = pin, stopAt(c)
	d := decision.Decision{Record: decision.Record{Family: "claude"}, ExplicitFamily: true, Source: "rules", Reason: "routing failed before account selection"}
	pick, reason, code, err := a.selectFamily(c, conf, "claude", pin)
	if err != nil {
		a.logDecision(c, conf, d)
		return a.fail(code, err.Error())
	}
	d.Account, d.Reason = pick.ID(), reason
	if pin != "" {
		d.Label = &decision.Label{Family: "claude", Account: pick.ID()}
	}
	spec := conf.Registry.Spec(pick)
	createArgs := func(slot int) []string {
		name := fmt.Sprintf("sb: %s %d", repo, slot)
		if strings.HasPrefix(full, "-") {
			return []string{"--name", name, "--cloud=" + full}
		}
		return []string{"--name", name, "--cloud", full}
	}
	now := time.Now().UTC()
	job := cloud.Job{ID: rand.Text(), Token: token, Repo: repo, Account: pick.ID(), Cwd: cwd, Role: role, Ticket: ticket, NextTurn: 2, CreatedAt: now, UpdatedAt: now}
	job.Refresh()
	limits := cloudLimits(conf.Cloud)
	path := a.cloudPath()
	if c.DryRun {
		return a.cloudClaudeDry(c, conf, d, job, req, limits, spec, createArgs, env, reason)
	}
	refuse := func(code int, err error) int {
		d.Reason = "not launched: " + err.Error() + "; " + d.Reason
		a.logDecision(c, conf, d)
		return a.fail(code, err.Error())
	}
	// An unwritable job state must be found before anything is sent.
	if err := cloud.Update(path, func(*cloud.Store) error { return nil }); err != nil {
		return refuse(1, err)
	}
	a.cloudRefresh(ctx, env, pick.ID(), repo)
	var res cloud.Reservation
	var reserved cloud.Job
	release := func() {}
	reserve := func() error {
		var unlock func()
		err := cloud.Update(path, func(s *cloud.Store) error {
			next, at := job, time.Now().UTC()
			next.CreatedAt, next.UpdatedAt = at, at
			r, err := s.Reserve(&next, req, limits, at)
			if err != nil {
				return err
			}
			res, reserved = r, next
			unlock, err = cloud.HoldLaunch(path, next.ID)
			return err
		})
		switch {
		case unlock == nil:
		case err != nil:
			unlock()
		default:
			release = sync.OnceFunc(unlock)
		}
		return err
	}
	err = reserve()
	var noRoom *cloud.FullError
	if q.WaitSlot > 0 && errors.As(err, &noRoom) && noRoom.Waitable {
		// Nothing is locked while waiting.
		a.diagnostic("waiting for a slot: " + noRoom.Reason)
		bounded, cancel := context.WithTimeout(ctx, q.WaitSlot)
		defer cancel()
		for delay := q.PollInterval; errors.As(err, &noRoom) && noRoom.Waitable; delay = min(delay*2, max(cloudMaxBackoff, q.PollInterval)) {
			if !a.sleep(bounded, delay) {
				break
			}
			a.cloudRefresh(bounded, env, pick.ID(), repo)
			err = reserve()
		}
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return refuse(1, errors.New("interrupted while waiting for a slot; nothing was sent"))
		case bounded.Err() != nil:
			err = fmt.Errorf("no slot came free within %s: %w", q.WaitSlot, err)
		}
	}
	if err != nil {
		return refuse(cloudCode(err, 1), err)
	}
	// Runs after the launch has ended, or to give up on it: the next sb then
	// resolves what is left.
	defer release()
	for _, old := range res.TookOver {
		a.diagnostic(fmt.Sprintf("closed job %s (%s, %s) by --take-over: %s. Its cloud session is not stopped: it may still be running and could still push", old.ID, old.Account, cmp.Or(old.SessionURL, "session not known"), req.TakeOver))
	}
	switch have, err := os.ReadFile(filepath.Join(root, cloud.HookPath)); {
	case err != nil:
		a.diagnostic("no reply hook in this checkout, so replies will not arrive: run sb cloud setup")
	case !bytes.Equal(have, cloud.HookScript):
		a.diagnostic("the reply hook in this checkout is not the current one: run sb cloud setup, or sessions cannot report their work and will not be reused")
	}
	if res.Replaces != nil {
		a.diagnostic(fmt.Sprintf("replacing the pooled session in slot %d, %s; it is not archived or deleted", res.Slot, res.Replaces.SessionURL))
	}
	a.diagnostic("using " + pick.ID())
	started := time.Now()
	finish := func(failure error) {
		elapsed, exit := time.Since(started).Milliseconds(), 0
		if failure != nil {
			exit = 1
			d.Reason = "launch failed: " + failure.Error() + "; " + d.Reason
		}
		d.ExitCode, d.DurationMS = &exit, &elapsed
		a.logDecision(c, conf, d)
	}
	// abandon ends a launch that failed. With sent false the job is forgotten,
	// else kept so that no second one is started for it.
	abandon := func(failure error, sent bool) int {
		var kept cloud.Job
		saveErr := cloud.Update(path, func(s *cloud.Store) error {
			if sent {
				kept = s.Unconfirmed(reserved.ID, time.Now().UTC())
			} else {
				s.Drop(reserved.ID)
			}
			return nil
		})
		switch {
		case saveErr != nil:
			failure = fmt.Errorf("%w; %w", failure, saveErr)
		case sent:
			check := cmp.Or(kept.SessionURL, "claude.ai/code")
			failure = fmt.Errorf("%w; no new session was started. Job %s tracks it: check %s or run sb cloud poll --job %s, and only if it never arrived run sb cloud close %s and start again", failure, reserved.ID, check, reserved.ID, reserved.ID)
		}
		if len(res.TookOver) > 0 {
			failure = fmt.Errorf("%w; the job taken over stays closed", failure)
		}
		finish(failure)
		return a.fail(1, failure.Error())
	}
	if err := cloud.Update(path, func(s *cloud.Store) error { return s.Sending(reserved.ID) }); err != nil {
		return abandon(err, false)
	}
	session := cloud.Session{ID: reserved.SessionID, URL: reserved.SessionURL, Title: reserved.Title}
	reused := res.Reuse
	if reused {
		a.diagnostic("sending to the pooled cloud session " + session.URL)
		outcome, err := a.deliver(ctx, spec, env, cwd, session.ID, full)
		switch outcome {
		case deliveryConfirmed:
		case deliveryRefused:
			a.diagnostic("the stored cloud session did not accept the message (missing, archived or unreachable); starting a new one. " + cloudResetNote)
			if err := cloud.Update(path, func(s *cloud.Store) error { s.Fallback(reserved.ID); return nil }); err != nil {
				return abandon(err, false)
			}
			reused = false
		case deliveryUnknown:
			return abandon(err, true)
		default:
			return abandon(err, false)
		}
	}
	if !reused {
		var sessionErr error
		args := createArgs(res.Slot)
		_, err = provider.Launch(spec, args, a.Home, env, false, func(tool string, args, env []string) (int, error) {
			wait, cancel := context.WithTimeout(ctx, cmp.Or(a.cloudTimeout, cloudCreateTimeout))
			defer cancel()
			session, sessionErr = cloud.Start(wait, tool, args, terminalEnv(env), cwd, cloud.TrustPolicy{Allowed: q.Trust, AtRoot: cwd == root})
			if sessionErr != nil {
				return 1, nil
			}
			return 0, nil
		})
		switch {
		case err != nil:
			return abandon(err, false)
		case errors.Is(sessionErr, cloud.ErrTrustRequired), errors.Is(sessionErr, cloud.ErrTrustNotRoot), errors.Is(sessionErr, cloud.ErrNotCreated), errors.Is(sessionErr, cloud.ErrNotRun):
			return abandon(sessionErr, false)
		case errors.Is(sessionErr, context.DeadlineExceeded):
			return abandon(errors.New("timed out waiting for the cloud session; run claude once in this folder with that account to finish any sign-in or setup prompt"), true)
		case errors.Is(sessionErr, context.Canceled):
			return abandon(errors.New("interrupted; a session may already exist"), true)
		case sessionErr != nil:
			return abandon(sessionErr, true)
		}
		// claude's report of the title can be empty or cut.
		session.Title = cmp.Or(session.Title, args[1])
	}
	finish(nil)
	reserved.SessionID, reserved.SessionURL, reserved.Title = session.ID, session.URL, clipTitle(session.Title)
	err = cloud.Update(path, func(s *cloud.Store) error {
		reserved = s.Delivered(reserved, !reused, time.Now().UTC())
		return nil
	})
	if err != nil {
		return a.fail(1, err.Error()+"; the message was sent to: "+session.URL)
	}
	// --wait must not look like a launch still running.
	release()
	return a.cloudFinish(ctx, c, gh, reserved, 1, q.CloudWait, limits.Quiet)
}

// cloudClaudeDry shows what a launch would do, writing no state.
func (a *App) cloudClaudeDry(c CLI, conf config.Config, d decision.Decision, job cloud.Job, req cloud.Request, limits cloud.Limits, spec provider.Spec, createArgs func(int) []string, env []string, reason string) int {
	fail := func(code int, err error) int {
		a.logDecision(c, conf, d)
		return a.fail(code, err.Error())
	}
	store, err := cloud.Load(a.cloudPath())
	if err != nil {
		return fail(1, err)
	}
	res, err := store.Reserve(&job, req, limits, time.Now().UTC())
	if err != nil {
		return fail(cloudCode(err, 1), err)
	}
	args := createArgs(max(res.Slot, 1))
	if _, err := provider.Launch(spec, args, a.Home, env, true, nil); err != nil {
		return fail(1, err)
	}
	marked := cloud.Mark("<prompt>", job.Token, 1)
	command := []string{"claude", "--name", args[1], "--cloud", marked}
	shown := "claude --name " + shellQuote(args[1]) + " --cloud '<prompt> [sb-cloud-job:" + job.Token + " turn:1]'"
	result := map[string]any{"dry_run": true, "account": job.Account, "reason": reason, "repo": job.Repo, "cwd": job.Cwd, "job_token": job.Token, "trust": c.Cloud.Claude.Trust, "session": "new", "slot": res.Slot, "role": job.Role}
	if res.Reuse {
		command = []string{"claude", "-p", marked, "--cloud", res.Session.SessionID, "--output-format", "json"}
		shown = "claude -p '<prompt> [sb-cloud-job:" + job.Token + " turn:1]' --cloud " + shellQuote(res.Session.SessionID) + " --output-format json"
		result["session"], result["session_id"] = "reuse", res.Session.SessionID
	}
	if job.Ticket != "" {
		result["ticket"] = job.Ticket
	}
	if res.Replaces != nil {
		result["replaces"] = res.Replaces.SessionID
	}
	if len(job.TookOver) > 0 {
		result["would_take_over"] = job.TookOver
	}
	result["command"] = command
	if id := a.logDecision(c, conf, d); id != "" {
		result["id"] = id
	}
	return a.emit(c, result, []string{job.Account + "\t" + job.Repo + "\t" + job.Token + "\tcd " + shellQuote(job.Cwd) + " && " + shown})
}

type delivery int

const (
	// deliveryConfirmed: claude reported ok.
	deliveryConfirmed delivery = iota
	// deliveryRefused: claude exited non-zero or reported ok:false.
	deliveryRefused
	// deliveryUnknown: the message may or may not have arrived.
	deliveryUnknown
	// deliveryNotStarted: claude did not run, so a new session would fail too.
	deliveryNotStarted
)

// deliver queues prompt into a cloud session with claude -p. Its output is read
// only for the delivery report and is never forwarded.
func (a *App) deliver(ctx context.Context, spec provider.Spec, env []string, dir, session, prompt string) (delivery, error) {
	bounded, cancel := context.WithTimeout(ctx, cmp.Or(a.cloudTimeout, cloudSendTimeout))
	defer cancel()
	var out bytes.Buffer
	code, err := provider.Launch(spec, followUpArgs(prompt, session), a.Home, env, false, provider.RunACP(bounded, dir, nil, &limitedWriter{&out, 64 << 10}, io.Discard))
	ok := deliveryReport(out.Bytes())
	switch {
	case err != nil:
		return deliveryNotStarted, err
	case code == 0 && ok != nil && *ok:
		return deliveryConfirmed, nil
	case bounded.Err() != nil:
		return deliveryUnknown, errors.New("timed out or interrupted; the message may still have been delivered (check the session before resending)")
	}
	unconfirmed := errors.New("claude did not confirm delivery; check the session before resending")
	switch {
	// A killed claude, or one contradicting its exit status, proves nothing.
	case code >= 128 || code < 0 || code != 0 && ok != nil && *ok:
		return deliveryUnknown, unconfirmed
	case code != 0 || ok != nil && !*ok:
		return deliveryRefused, unconfirmed
	}
	return deliveryUnknown, unconfirmed
}

// followUpArgs keeps a prompt starting with a dash from being read as a flag.
func followUpArgs(prompt, session string) []string {
	if strings.HasPrefix(prompt, "-") {
		return []string{"-p", "--cloud", session, "--output-format", "json", "--", prompt}
	}
	return []string{"-p", prompt, "--cloud", session, "--output-format", "json"}
}

func (a *App) cloudSession(c CLI, accountFlag bool) int {
	q := c.Cloud.Session
	if q.Repo != "" && !cloud.ValidRepo(q.Repo) {
		return a.fail(2, "--repo must be owner/name")
	}
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	account, err := cloudPin(c, conf.Registry, "", accountFlag)
	if err != nil {
		return a.fail(2, err.Error())
	}
	repo := q.Repo
	// A reset is always scoped to a repository.
	if q.CWD != "" || q.Reset && repo == "" {
		cwd, err := cloudCwd(q.CWD)
		if err != nil {
			return a.fail(2, err.Error())
		}
		if repo, err = (cloud.Git{Dir: cwd, Env: a.cloudEnv(conf.Webhook, "")}).Repo(context.Background(), q.Repo); err != nil {
			return a.fail(2, err.Error())
		}
	}
	path := a.cloudPath()
	store, err := cloud.Load(path)
	if err != nil {
		return a.fail(1, err.Error())
	}
	sessions := store.ListShared(repo, account, q.Slot)
	if q.Reset && !c.DryRun && len(sessions) > 0 {
		err = cloud.Update(path, func(s *cloud.Store) error {
			store, sessions = *s, s.ForgetShared(repo, account, q.Slot)
			return nil
		})
		if err != nil {
			return a.fail(1, err.Error())
		}
	}
	verb := ""
	switch {
	case q.Reset && c.DryRun:
		verb = "would_forget\t"
	case q.Reset:
		verb = "forgot\t"
	}
	now, quiet := time.Now(), conf.Cloud.Quiet()
	rows, lines, idle := []cloudSessionRow{}, []string{}, false
	for _, s := range sessions {
		row := cloudSessionRow{SharedSession: s}
		var job *cloud.Job
		row.State, job = store.SessionState(s)
		state := row.State
		switch row.State {
		case cloud.SessionUnpushed:
			state = "holds unpushed work"
		case cloud.SessionUnknown:
			state = "work state unknown"
		}
		if job != nil {
			row.JobID, row.Ticket, row.Work = job.ID, job.Ticket, job.Work
			if row.Quiet = job.QuietSince(now, quiet); row.Quiet {
				state += ", no reply for a while (sb cloud close " + job.ID + ")"
			}
		}
		line := fmt.Sprintf("%s%s\t%s\t%s\t%s\tjobs %d\tlast used %s\tslot %d\t%s\t%s\tticket %s", verb, s.Repo, s.Account, terminalSafe(s.SessionID), terminalSafe(s.SessionURL), s.JobsSent, s.LastUsed.UTC().Format(time.RFC3339), s.Slot, terminalSafe(s.Role), state, cmp.Or(terminalSafe(row.Ticket), "-"))
		finished := row.State == cloud.SessionFree || row.State == cloud.SessionUnknown || row.State == cloud.SessionUnpushed
		// Since the last send, or the last hook record if later.
		since := s.LastUsed
		if job != nil && job.SeenAt.After(since) {
			since = job.SeenAt
		}
		if row.Idle = finished && now.Sub(since) > quiet; row.Idle {
			line, idle = line+"\tidle", true
		}
		rows, lines = append(rows, row), append(lines, line)
	}
	if len(sessions) == 0 {
		lines = append(lines, "no stored cloud session")
	}
	if !q.Reset {
		result := map[string]any{"sessions": rows}
		if idle {
			result["note"] = cloudIdleNote
			lines = append(lines, cloudIdleNote)
		}
		return a.emit(c, result, lines)
	}
	if len(sessions) > 0 {
		lines = append(lines, cloudResetNote)
	}
	return a.emit(c, map[string]any{"dry_run": c.DryRun, "forgotten": rows, "note": cloudResetNote}, lines)
}

// cloudSessionRow is one pooled session as sb cloud session reports it.
type cloudSessionRow struct {
	cloud.SharedSession
	State string `json:"state"`
	// JobID and Ticket are those of the unfinished job, else of the last one.
	JobID  string      `json:"job_id,omitempty"`
	Ticket string      `json:"ticket,omitempty"`
	Quiet  bool        `json:"quiet,omitempty"`
	Idle   bool        `json:"idle"`
	Work   *cloud.Work `json:"work,omitempty"`
}

func (a *App) cloudClose(c CLI) int {
	q := c.Cloud.Close
	reason := "closed by sb cloud close"
	if q.Reason != "" {
		var err error
		if reason, err = cloudName("--reason", q.Reason, 200); err != nil {
			return a.fail(2, err.Error())
		}
	}
	path := a.cloudPath()
	store, err := cloud.Load(path)
	if err != nil {
		return a.fail(1, err.Error())
	}
	job, retired, err := store.Close(q.ID, reason, time.Now())
	if err != nil {
		return a.fail(2, err.Error())
	}
	if !c.DryRun {
		err = cloud.Update(path, func(s *cloud.Store) error {
			job, retired, err = s.Close(job.ID, reason, time.Now())
			return err
		})
		if err != nil {
			return a.fail(1, err.Error())
		}
	}
	verb := "closed"
	if c.DryRun {
		verb = "would_close"
	}
	if retired == nil {
		retired = []cloud.SharedSession{}
	}
	lines := []string{verb + "\t" + job.ID + "\t" + job.Repo + "\t" + job.Account + "\t" + cmp.Or(terminalSafe(job.SessionURL), "session not known"), cloudCloseNote}
	return a.emit(c, map[string]any{"dry_run": c.DryRun, "job": job, "retired": retired, "note": cloudCloseNote}, lines)
}

// terminalEnv gives claude a usable terminal type inside the pseudo-terminal.
func terminalEnv(env []string) []string {
	out := slices.Clone(env)
	for i, entry := range out {
		if value, ok := strings.CutPrefix(entry, "TERM="); ok {
			if value == "" || value == "dumb" {
				out[i] = "TERM=xterm-256color"
			}
			return out
		}
	}
	return append(out, "TERM=xterm-256color")
}

func clipTitle(s string) string {
	if r := []rune(s); len(r) > 200 {
		return string(r[:200])
	}
	return s
}

// cloudFinish optionally waits for turn's reply and prints the job.
func (a *App) cloudFinish(ctx context.Context, c CLI, gh cloud.GitHub, job cloud.Job, turn int, w CloudWait, quiet time.Duration) int {
	var waitErr error
	if w.Wait {
		a.diagnostic("waiting for the reply to turn " + fmt.Sprint(turn) + " of " + job.ID)
		bounded, cancel := context.WithTimeout(ctx, w.Timeout)
		defer cancel()
		answered := func(s cloud.Store) bool { j := s.Find(job.ID); return j != nil && j.Replied(turn) }
		_, pollErr := a.watchReplies(bounded, gh, []string{job.Repo}, w.PollInterval, max(cloudMaxBackoff, w.PollInterval), answered)
		store, err := cloud.Load(a.cloudPath())
		if err != nil {
			return a.fail(1, err.Error())
		}
		if latest := store.Find(job.ID); latest != nil {
			job = *latest
		}
		if !job.Replied(turn) {
			waitErr = errors.New("no reply yet; check later with sb cloud poll --job " + job.ID)
			if pollErr != nil {
				waitErr = fmt.Errorf("%w (last poll: %w)", waitErr, pollErr)
			}
		}
	}
	if store, err := cloud.Load(a.cloudPath()); err == nil {
		if latest := store.Find(job.ID); latest != nil {
			job = store.Annotate(*latest, time.Now(), quiet)
		}
	}
	if code := a.emit(c, job, []string{cloudLine(job)}); code != 0 {
		return code
	}
	if waitErr != nil {
		return a.fail(1, waitErr.Error())
	}
	return 0
}

// cloudLine is one job as tab-separated text; reply text is made terminal-safe.
func cloudLine(j cloud.Job) string {
	reply := ""
	for _, r := range j.Replies {
		if r.Event == "Stop" {
			reply = r.Message
		}
	}
	reply = terminalSafe(reply)
	return fmt.Sprintf("%s\t%s\t%s\t%s\tturn %d\t%s\t%s", j.ID, j.Repo, j.Account, j.State, j.Turn, j.SessionURL, reply)
}

// terminalSafe blanks control and format characters in untrusted text.
func terminalSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
}

func (a *App) cloudSend(c CLI, accountFlag bool) int {
	q := c.Cloud.Send
	if err := checkWait(q.CloudWait); err != nil {
		return a.fail(2, err.Error())
	}
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	path := a.cloudPath()
	store, err := cloud.Load(path)
	if err != nil {
		return a.fail(1, err.Error())
	}
	found, err := store.Lookup(q.ID)
	if err != nil {
		return a.fail(2, err.Error())
	}
	job := *found
	limits := cloudLimits(conf.Cloud)
	pin, err := cloudPin(c, conf.Registry, "", accountFlag)
	if err != nil {
		return a.fail(2, err.Error())
	}
	pick, err := conf.Registry.Parse(cmp.Or(pin, job.Account))
	if err != nil || pick.Tool != "claude" {
		return a.fail(2, "the job's account is not configured; pass --account")
	}
	prompt, err := a.cloudPrompt(q.CloudPrompt)
	if err != nil {
		return a.fail(2, err.Error())
	}
	turn := job.NextTurn
	full, err := markedPrompt(prompt, job.Token, turn)
	if err != nil {
		return a.fail(2, err.Error())
	}
	env := a.cloudEnv(conf.Webhook, "")
	var gh cloud.GitHub
	if q.Wait && !c.DryRun {
		if gh, err = a.github(env); err != nil {
			return a.fail(2, err.Error())
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if !c.DryRun && store.CheckSend(&job, pick.ID(), limits, time.Now()) != nil {
		// A job in the way may have been answered since.
		a.cloudRefresh(ctx, env, pick.ID(), job.Repo)
		if store, err = cloud.Load(path); err != nil {
			return a.fail(1, err.Error())
		}
		if found = store.Find(job.ID); found != nil {
			job = *found
		}
	}
	if err := store.CheckSend(&job, pick.ID(), limits, time.Now()); err != nil {
		return a.fail(cloudCode(err, 2), err.Error())
	}
	conf.Pin, conf.StopAt = pick.ID(), stopAt(c)
	d := decision.Decision{Record: decision.Record{Family: "claude", Account: pick.ID()}, ExplicitFamily: true, Source: "rules", Reason: "cloud follow-up on the job's account"}
	if msg, _ := a.stopAtPinned(c, conf, pick); msg != "" {
		a.logDecision(c, conf, d)
		return a.fail(3, msg)
	}
	spec := conf.Registry.Spec(pick)
	args := followUpArgs(full, job.SessionID)
	if c.DryRun {
		if _, err := provider.Launch(spec, args, a.Home, env, true, nil); err != nil {
			a.logDecision(c, conf, d)
			return a.fail(1, err.Error())
		}
		command := []string{"claude", "-p", cloud.Mark("<prompt>", job.Token, turn), "--cloud", job.SessionID, "--output-format", "json"}
		result := map[string]any{"dry_run": true, "account": pick.ID(), "id": job.ID, "repo": job.Repo, "job_token": job.Token, "turn": turn, "command": command}
		a.logDecision(c, conf, d)
		return a.emit(c, result, []string{pick.ID() + "\t" + job.ID + "\tturn " + fmt.Sprint(turn)})
	}
	// Reserve the turn first: after a timeout the message may still arrive, so its
	// number is never used twice.
	var before cloud.Job
	err = cloud.Update(path, func(s *cloud.Store) error {
		j := s.Find(job.ID)
		if j == nil || j.NextTurn != turn {
			return errors.New("the job changed while sending; try again")
		}
		now := time.Now().UTC()
		if err := s.CheckSend(j, pick.ID(), limits, now); err != nil {
			return err
		}
		before = *j
		j.NextTurn++
		j.PendingTurn, j.SentAt = turn, now
		return nil
	})
	if err != nil {
		a.logDecision(c, conf, d)
		return a.fail(cloudCode(err, 1), err.Error())
	}
	dir := job.Cwd
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		dir = ""
	}
	started := time.Now()
	outcome, err := a.deliver(ctx, spec, env, dir, job.SessionID, full)
	elapsed := time.Since(started).Milliseconds()
	exit := 0
	if err != nil {
		exit = 1
		d.Reason = "launch failed: " + err.Error() + "; " + d.Reason
	}
	d.ExitCode, d.DurationMS = &exit, &elapsed
	a.logDecision(c, conf, d)
	if err != nil {
		if outcome == deliveryRefused || outcome == deliveryNotStarted {
			// Certainly not delivered: the job is as it was.
			undo := cloud.Update(path, func(s *cloud.Store) error {
				if j := s.Find(job.ID); j != nil && j.PendingTurn == turn {
					j.PendingTurn, j.SentAt = before.PendingTurn, before.SentAt
				}
				return nil
			})
			if undo != nil {
				err = fmt.Errorf("%w; %w", err, undo)
			}
		}
		return a.fail(1, err.Error())
	}
	err = cloud.Update(path, func(s *cloud.Store) error {
		j := s.Find(job.ID)
		if j == nil {
			return errors.New("the job is no longer tracked")
		}
		j.Turn, j.UpdatedAt = max(j.Turn, turn), time.Now().UTC()
		j.Refresh()
		s.TouchShared(j.Repo, j.SessionID, j.UpdatedAt)
		job = *j
		return nil
	})
	if err != nil {
		return a.fail(1, "the message was sent, but "+err.Error())
	}
	return a.cloudFinish(ctx, c, gh, job, turn, q.CloudWait, limits.Quiet)
}

// deliveryReport reads claude's {ok, session_id, url} report; nil without one.
func deliveryReport(out []byte) *bool {
	var report struct {
		OK *bool `json:"ok"`
	}
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	if json.Unmarshal(bytes.TrimSpace(out), &report) != nil && json.Unmarshal(lines[len(lines)-1], &report) != nil {
		return nil
	}
	return report.OK
}

// sleep waits for d; false means ctx ended first.
func (a *App) sleep(ctx context.Context, d time.Duration) bool {
	if a.cloudSleep != nil {
		return a.cloudSleep(ctx, d)
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// watchReplies polls repos until done reports true (nil: after one round) or ctx
// ends. The wait doubles up to maxBackoff while nothing changes and returns to
// interval when replies arrive. The error is that of the last round. A first
// round cut short by ctx is an error, and what it did not poll is incomplete.
func (a *App) watchReplies(ctx context.Context, gh cloud.GitHub, repos []string, interval, maxBackoff time.Duration, done func(cloud.Store) bool) ([]cloud.Result, error) {
	path := a.cloudPath()
	results := make([]cloud.Result, len(repos))
	for i, repo := range repos {
		results[i] = cloud.Result{Repo: repo, Status: "not_modified"}
	}
	delay := interval
	var last error
	complete := false // one whole round finished
	for {
		added, changed := 0, false
		var round error
		for i, repo := range repos {
			r, err := cloud.Poll(ctx, gh, path, repo, time.Now)
			if ctx.Err() != nil && err != nil {
				if complete {
					return results, cmp.Or(round, last)
				}
				for k := i; k < len(results); k++ {
					results[k].Status = "incomplete"
				}
				return results, cmp.Or(round, fmt.Errorf("%s: poll cut short (timed out or interrupted)", repo))
			}
			if err != nil {
				round = fmt.Errorf("%s: %w", repo, err)
				results[i].Status = "error"
				continue
			}
			added += r.NewReplies
			changed = changed || r.Status == "updated"
			results[i].Status, results[i].NewReplies = r.Status, results[i].NewReplies+r.NewReplies
			results[i].Skipped = r.Skipped
		}
		last, complete = round, true
		if done == nil {
			return results, last
		}
		store, err := cloud.Load(path)
		if err != nil {
			return results, err
		}
		if done(store) {
			return results, nil
		}
		switch {
		case added > 0:
			delay = interval
			a.diagnostic(fmt.Sprintf("%d new replies", added))
		case !changed:
			delay = min(delay*2, maxBackoff)
		}
		if !a.sleep(ctx, delay) {
			return results, last
		}
	}
}

func (a *App) cloudPoll(c CLI) int {
	q := c.Cloud.Poll
	if c.DryRun {
		return a.fail(2, "cloud poll updates local state and has no --dry-run; use sb jobs to read it")
	}
	if q.Watch && (q.Interval < time.Second || q.MaxBackoff < q.Interval || q.Timeout <= 0 || q.Timeout > 24*time.Hour) {
		return a.fail(2, "--interval must be at least 1s, --max-backoff at least --interval, and --timeout in (0, 24h]")
	}
	if q.Repo != "" && !cloud.ValidRepo(q.Repo) {
		return a.fail(2, "--repo must be owner/name")
	}
	store, err := cloud.Load(a.cloudPath())
	if err != nil {
		return a.fail(1, err.Error())
	}
	var job cloud.Job
	repos := []string{}
	add := func(repo string) {
		if !slices.ContainsFunc(repos, func(v string) bool { return strings.EqualFold(v, repo) }) {
			repos = append(repos, repo)
		}
	}
	switch {
	case q.Job != "":
		found, err := store.Lookup(q.Job)
		if err != nil {
			return a.fail(2, err.Error())
		}
		if q.Repo != "" && !strings.EqualFold(q.Repo, found.Repo) {
			return a.fail(2, "--repo does not match the job")
		}
		job = *found
		add(job.Repo)
	case q.Repo != "":
		add(q.Repo)
	default:
		for _, j := range store.Jobs {
			if cloud.ValidRepo(j.Repo) {
				add(j.Repo)
			}
		}
		slices.Sort(repos)
	}
	results := []cloud.Result{}
	var pollErr error
	if len(repos) > 0 {
		conf, err := a.loadConfig(c)
		if err != nil {
			return a.fail(2, err.Error())
		}
		gh, err := a.github(a.cloudEnv(conf.Webhook, ""))
		if err != nil {
			return a.fail(2, err.Error())
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		var done func(cloud.Store) bool
		if q.Watch {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, q.Timeout)
			defer cancel()
			done = func(s cloud.Store) bool {
				if q.Job == "" {
					return false
				}
				j := s.Find(job.ID)
				return j != nil && j.Replied(j.Turn)
			}
		}
		results, pollErr = a.watchReplies(ctx, gh, repos, q.Interval, q.MaxBackoff, done)
		if store, err = cloud.Load(a.cloudPath()); err != nil {
			return a.fail(1, err.Error())
		}
	}
	rows := []cloud.Job{}
	lines := []string{}
	now, quiet, silent := time.Now(), a.quietAfter(c), []string{}
	for _, j := range store.Jobs {
		if q.Job != "" && j.ID != job.ID || !slices.ContainsFunc(repos, func(v string) bool { return strings.EqualFold(v, j.Repo) }) {
			continue
		}
		if j = store.Annotate(j, now, quiet); j.Quiet {
			silent = append(silent, j.ID)
		}
		rows = append(rows, j)
		lines = append(lines, cloudLine(j))
	}
	if code := a.emit(c, map[string]any{"repos": results, "jobs": rows}, lines); code != 0 {
		return code
	}
	for _, r := range results {
		for _, f := range r.Skipped {
			a.diagnostic(fmt.Sprintf("%s: skipped oversized reply file %s (%d bytes)", r.Repo, terminalSafe(f.Path), f.Size))
		}
	}
	if len(silent) > 0 {
		a.diagnostic("no reply for a while from job " + strings.Join(silent, ", ") + ": check the session, or sb cloud close <id>")
	}
	if pollErr != nil {
		return a.fail(1, pollErr.Error())
	}
	if q.Watch && q.Job != "" && (len(rows) == 0 || !rows[0].Replied(rows[0].Turn)) {
		return a.fail(1, "no reply to the latest turn yet")
	}
	return 0
}

func (a *App) cloudSetup(c CLI) int {
	q := c.Cloud.Setup
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	secretEnv := cmp.Or(q.WebhookSecretEnv, cloudWebhookEnv)
	secret := ""
	if q.WebhookURL != "" {
		if (config.Webhook{URL: q.WebhookURL, SecretEnv: secretEnv, Timeout: "1s"}).Validate() != nil {
			return a.fail(2, "--webhook-url must be an HTTP(S) URL without credentials or whitespace, and --webhook-secret-env a variable name")
		}
		if secret = a.value(secretEnv); secret == "" {
			return a.fail(2, "the environment variable "+secretEnv+" holding the webhook secret is empty")
		}
	} else if q.WebhookSecretEnv != "" {
		return a.fail(2, "--webhook-secret-env needs --webhook-url")
	}
	cwd, err := cloudCwd(q.CWD)
	if err != nil {
		return a.fail(2, err.Error())
	}
	env := a.cloudEnv(conf.Webhook, secretEnv)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	git := cloud.Git{Dir: cwd, Env: env}
	plan, err := cloud.PlanSetup(ctx, git, q.Branch, q.PR)
	if err != nil {
		return a.fail(2, err.Error())
	}
	repo, err := git.Repo(ctx, q.Repo)
	if err != nil {
		return a.fail(2, err.Error())
	}
	var gh cloud.GitHub
	if q.WebhookURL != "" && !c.DryRun {
		if gh, err = a.github(env); err != nil {
			return a.fail(2, err.Error())
		}
	}
	files := []string{cloud.HookPath, cloud.SettingsPath}
	result := map[string]any{"dry_run": c.DryRun, "repo": repo, "files": files, "branch": plan.Branch, "pr": plan.PR, "pull_request": nil, "webhook": nil}
	shownURL := ""
	if u, err := url.Parse(q.WebhookURL); err == nil && q.WebhookURL != "" {
		// A query string can carry a token.
		u.RawQuery, u.Fragment = "", ""
		shownURL = u.String()
	}
	if c.DryRun {
		if shownURL != "" {
			result["webhook"] = map[string]any{"url": shownURL, "events": []string{"push"}}
		}
		lines := []string{"would write " + strings.Join(files, " and "), "would commit on " + plan.Branch + " and push to origin"}
		if plan.PR {
			lines = append(lines, "would open a pull request")
		}
		if shownURL != "" {
			lines = append(lines, "would create a push webhook to "+shownURL)
		}
		return a.emit(c, result, lines)
	}
	a.diagnostic("cloud replies are pushed to the replies branch: anyone who can read " + repo + " can read them")
	pr, err := plan.Apply(ctx, git, repo)
	if err != nil {
		return a.fail(1, err.Error())
	}
	lines := []string{"installed\t" + repo + "\t" + plan.Branch}
	if pr != "" {
		result["pull_request"] = pr
		lines = append(lines, "pull_request\t"+pr)
	}
	if gh != nil {
		status, err := createWebhook(ctx, gh, repo, q.WebhookURL, secret)
		if err != nil {
			return a.fail(1, "the hook is installed, but "+err.Error())
		}
		result["webhook"] = status
		lines = append(lines, "webhook\t"+status+"\t"+shownURL)
	}
	return a.emit(c, result, lines)
}

func (a *App) cloudClean(c CLI) int {
	q := c.Cloud.Clean
	if q.Repo != "" && !cloud.ValidRepo(q.Repo) {
		return a.fail(2, "--repo must be owner/name")
	}
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	env := a.cloudEnv(conf.Webhook, "")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	repo := q.Repo
	// --repo alone needs no checkout.
	if repo == "" || q.CWD != "" {
		cwd, err := cloudCwd(q.CWD)
		if err != nil {
			return a.fail(2, err.Error())
		}
		if repo, err = (cloud.Git{Dir: cwd, Env: env}).Repo(ctx, q.Repo); err != nil {
			return a.fail(2, err.Error())
		}
	}
	gh, err := a.github(env)
	if err != nil {
		return a.fail(2, err.Error())
	}
	bounded, cancel := context.WithTimeout(ctx, cloudCleanTimeout)
	defer cancel()
	result, err := cloud.Clean(bounded, gh, a.cloudPath(), repo, c.DryRun)
	if err != nil {
		return a.fail(1, err.Error())
	}
	verb, rewrote := "removed", "rewritten"
	if c.DryRun {
		verb, rewrote = "would_remove", "would_rewrite"
	}
	lines := []string{}
	for _, f := range result.Removed {
		lines = append(lines, verb+"\t"+terminalSafe(f.Path)+"\t"+f.Reason)
	}
	for _, f := range result.Rewritten {
		lines = append(lines, rewrote+"\t"+terminalSafe(f.Path)+"\t"+f.Reason)
	}
	for _, f := range result.Kept {
		lines = append(lines, "kept\t"+terminalSafe(f.Path)+"\t"+f.Reason)
	}
	switch result.Status {
	case "no_branch":
		lines = append(lines, "nothing to remove: there is no replies branch")
	case "nothing_to_remove":
		lines = append(lines, "nothing to remove: no reply file is safe to delete or rewrite")
	}
	lines = append(lines, cloudSessionsNote)
	return a.emit(c, struct {
		cloud.CleanResult
		Note string `json:"note"`
	}{result, cloudSessionsNote}, lines)
}

// createWebhook adds a push webhook. The secret travels only in the body.
func createWebhook(ctx context.Context, gh cloud.GitHub, repo, target, secret string) (string, error) {
	body, err := json.Marshal(map[string]any{"name": "web", "active": true, "events": []string{"push"}, "config": map[string]string{"url": target, "content_type": "json", "secret": secret, "insecure_ssl": "0"}})
	if err != nil {
		return "", errors.New("cannot build the webhook")
	}
	resp, err := gh.Do(ctx, "POST", "/repos/"+repo+"/hooks", "", body)
	switch {
	case err != nil:
		return "", err
	case resp.Status == 201:
		return "created", nil
	case resp.Status == 422 && bytes.Contains(resp.Body, []byte("already exists")):
		// Its secret is left as it was.
		return "exists", nil
	}
	return "", fmt.Errorf("GitHub did not create the webhook (HTTP %d); check admin access", resp.Status)
}

func cloudContract() map[string]any {
	job := []string{"id", "job_token", "repo", "account", "cwd", "title", "session_id", "session_url", "hook_session_id", "turn", "next_turn", "state", "summary", "created_at", "updated_at", "replies", "replied_turn", "skipped_file", "role", "ticket", "pending_turn", "launch", "sent_at", "seen_at", "reused", "session_hook", "work", "work_at", "closed_at", "close_reason", "taken_over_by", "took_over", "take_over_reason", "started", "quiet"}
	return map[string]any{
		"usage": []string{
			"sb cloud claude [profile] [--cwd DIR] [--repo OWNER/NAME] (--prompt TEXT | --prompt-file FILE|-) [--role NAME] [--ticket KEY [--take-over REASON]] [--trust] [--new-session] [--reuse-unknown] [--wait-slot 30m] [--wait] [--timeout 5m] [--poll-interval 5s]",
			"sb cloud send <id> (--prompt TEXT | --prompt-file FILE|-) [--wait] [--timeout 5m] [--poll-interval 5s]",
			"sb cloud session [--repo OWNER/NAME] [--account ACCOUNT] [--cwd DIR] [--slot N] [--reset] [--dry-run]",
			"sb cloud close <id> [--reason TEXT] [--dry-run]",
			"sb cloud poll [--repo OWNER/NAME] [--job ID] [--watch] [--interval 5s] [--max-backoff 60s] [--timeout 5m]",
			"sb cloud clean [--repo OWNER/NAME] [--cwd DIR] [--dry-run]",
			"sb cloud setup [--cwd DIR] [--repo OWNER/NAME] [--pr] [--branch NAME] [--webhook-url URL] [--webhook-secret-env VAR]",
		},
		"job":          job,
		"session_name": "sb cloud claude passes --name 'sb: <owner/name> <slot>' when it creates a session",
		"reuse":        "a pool of cloud.pool_size sessions per repository and account; a job goes into a free one of its role (the last used first) with claude -p --cloud, else a new one if there is room; free means no unfinished job and a last reply hook report with nothing unpushed or uncommitted; a refused message (non-zero exit or ok:false) falls back once to a new session, never when delivery is unknown",
		"pool":         "cloud.pool_size sessions per repository and account, cloud.account_limit unfinished jobs per account; a job quiet for cloud.quiet_after stops counting against the account",
		"ticket":       "one unfinished job per repository, --ticket and role, across accounts",
		"job_flags":    map[string]string{"started": "false: the current reply hook has not reported the job yet; absent: not known", "quiet": "true: unfinished with no hook record for cloud.quiet_after", "closed_at": "abandoned by sb cloud close or --take-over; state is unchanged"},
		"work":         []string{"branch", "head", "pushed", "uncommitted", "stashes", "unpushed_branches", "unsafe_worktrees"},
		"close":        map[string]any{"fields": []string{"dry_run", "job", "retired", "note"}},
		"session":      map[string]any{"fields": []string{"sessions", "note"}, "session_fields": []string{"repo", "account", "slot", "role", "session_id", "session_url", "title", "jobs_sent", "created_at", "last_used", "state", "job_id", "ticket", "quiet", "idle", "work", "pending", "hook", "hook_at"}, "states": []string{cloud.SessionStarting, cloud.SessionBusy, cloud.SessionFree, cloud.SessionUnpushed, cloud.SessionUnknown}, "reset_fields": []string{"dry_run", "forgotten", "note"}},
		"clean":        map[string]any{"fields": []string{"repo", "status", "dry_run", "removed", "rewritten", "kept", "commit", "note"}, "file_fields": []string{"path", "reason"}, "status": []string{"removed", "would_remove", "nothing_to_remove", "no_branch"}, "sessions": cloudSessionsNote},
		"states":       []string{"running", "ok"},
		"reply":        []string{"turn", "hook_event_name", "timestamp", "message"},
		"poll":         map[string]any{"fields": []string{"repos", "jobs"}, "repo_fields": []string{"repo", "status", "new_replies", "skipped"}, "skipped_fields": []string{"path", "size"}, "status": []string{"updated", "not_modified", "no_branch", "error", "incomplete"}},
		"setup":        []string{"dry_run", "repo", "files", "branch", "pr", "pull_request (URL|null)", "webhook (created|exists|null; dry run: {url, events}|null)"},
		"exit":         "0 success; 1 launch, delivery, GitHub or --wait failure (the job stays tracked if it may have been sent); 2 invalid input; 3 no eligible account; 4 no room (pool, account limit or busy session), nothing sent; 5 ticket held by an unfinished job, nothing sent",
		"limits":       "prompt argument 100 KiB; reply file 5 MiB; reply 16 KiB; 50 replies per job; 200 jobs (unfinished ones are never dropped)",
	}
}

// limitedWriter keeps the first left bytes and drops the rest.
type limitedWriter struct {
	out  *bytes.Buffer
	left int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	n := min(len(p), w.left)
	w.out.Write(p[:n])
	w.left -= n
	return len(p), nil
}
