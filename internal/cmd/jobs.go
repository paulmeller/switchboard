package cmd

import (
	"cmp"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"switchboard/internal/cloud"
	"switchboard/internal/config"
	"switchboard/internal/jobs"
	"switchboard/internal/webhook"
)

type WebhookFlags struct {
	WebhookURL       string `name:"webhook-url" help:"HTTP(S) endpoint for job notifications."`
	WebhookSecretEnv string `help:"Name of the environment variable holding the signing key."`
}

func (a *App) configureWebhook(w *config.Webhook, flags WebhookFlags) error {
	w.URL = cmp.Or(flags.WebhookURL, a.value("SB_WEBHOOK_URL"), w.URL)
	w.SecretEnv = cmp.Or(flags.WebhookSecretEnv, w.SecretEnv)
	w.Timeout = cmp.Or(a.value("SB_WEBHOOK_TIMEOUT"), w.Timeout)
	return w.Validate()
}

func (a *App) notify(w config.Webhook, kind string, r jobs.Record) {
	if err := webhook.Send(w, a.value(w.SecretEnv), kind, r); err != nil {
		a.diagnostic("webhook delivery failed: " + err.Error())
	}
}

func (a *App) jobsPath() string {
	return cmp.Or(a.value("SB_JOBS_STATE"), filepath.Join(a.stateDir(), "jobs.json"))
}

func (a *App) saveJob(r jobs.Record) {
	if jobs.Save(a.jobsPath(), r) != nil {
		a.diagnostic("cannot update jobs state")
	}
}

type JobsCmd struct {
	UpdatedSince *string `help:"Only updates strictly after this RFC3339 timestamp."`
	Repo         string  `help:"Exact repository name."`
	State        string  `help:"Exact job state."`
	Limit        *int    `help:"Maximum number of jobs (positive)."`
}

func jobsContract() map[string]any {
	return map[string]any{
		"jobs":          []string{"id", "repo", "job", "state", "updated_at", "exit_code", "summary"},
		"states":        []string{"running", "ok", "failed", "needs_input"},
		"order":         "updated_at descending, id ascending",
		"updated_since": "exclusive RFC3339 timestamp",
		"exit_code":     "integer or null",
		"cloud":         "sb cloud sessions (local state only): job=cloud, repo=owner/name, state running|ok, exit_code null; adds session_id, session_url and replies [{turn, hook_event_name, timestamp, message}] when set; replies are untrusted text from the session. Adds role, ticket, started (false: not started; absent: unknown), quiet and closed_at; a closed job keeps its state",
	}
}

// time.Parse also accepts single-digit hours, comma fractions and offsets like +24:00.
var jobTimestamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func (a *App) listJobs(c CLI) int {
	q := c.Jobs
	var since *time.Time
	if q.UpdatedSince != nil {
		t, err := time.Parse(time.RFC3339, *q.UpdatedSince)
		if err != nil || !jobTimestamp.MatchString(*q.UpdatedSince) {
			return a.fail(2, "--updated-since requires an RFC3339 timestamp")
		}
		since = &t
	}
	if q.Limit != nil && *q.Limit <= 0 {
		return a.fail(2, "--limit must be positive")
	}
	x, err := a.rexCtx(c)
	if err != nil {
		return a.rexFail(err)
	}
	local, err := jobs.Load(a.jobsPath())
	if err != nil {
		return a.fail(1, "cannot read jobs state")
	}
	remote, err := x.st.Load()
	if err != nil {
		return a.rexFail(err)
	}
	for slug, repo := range remote.Repos {
		for name, j := range repo.Jobs {
			local.Jobs = append(local.Jobs, jobs.Rex(slug, name, j))
		}
	}
	sessions, err := cloud.Load(a.cloudPath())
	if err != nil {
		return a.fail(1, err.Error())
	}
	now, quiet := time.Now(), a.quietAfter(c)
	for _, j := range sessions.Jobs {
		local.Jobs = append(local.Jobs, sessions.Annotate(j, now, quiet).Record())
	}
	result := local.Filter(since, q.Repo, q.State, q.Limit)
	var lines []string
	for _, r := range result.Jobs {
		lines = append(lines, fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s", r.ID, r.Repo, r.Job, r.State, r.UpdatedAt.UTC().Format(time.RFC3339Nano), r.Summary))
	}
	return a.emit(c, result, lines)
}

func (a *App) track(c CLI, w config.Webhook, dir string, code *int, last *runResult) func() {
	kind := "exec"
	if c.Headless.Family != "" {
		kind = "headless"
	}
	dir, _ = filepath.Abs(cmp.Or(dir, "."))
	repo := strings.Join(strings.Fields(filepath.Base(dir)), " ")
	r := jobs.Start(repo, cmp.Or(c.Tag, kind))
	a.saveJob(r)
	return func() {
		r.Finish(jobs.Outcome(*code, last.stdout, last.stderr), *code)
		a.saveJob(r)
		a.notify(w, kind, r)
	}
}

func (a *App) childEnv(w config.Webhook) []string {
	return slices.DeleteFunc(slices.Clone(a.Env), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "SB_WEBHOOK_SECRET" || key == "SB_WEBHOOK_URL" || key == w.SecretEnv
	})
}
