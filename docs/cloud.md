# Cloud Claude Code jobs (`sb cloud`)

[Back to the README](../README.md).

`sb cloud` starts Claude Code sessions that run in Anthropic's cloud, sends them
follow-ups and collects their replies. It launches the genuine `claude` CLI with
the account you choose; sb is not a proxy and stores no credentials.

## Workflow

```sh
# 1. Once per repository: install the reply hook (commits and pushes it).
sb cloud setup --cwd ~/code/app --pr

# 2. Start a job. Without a profile, the Claude account is balanced.
sb cloud claude --cwd ~/code/app --prompt 'fix the flaky test' --wait
sb cloud claude work --cwd ~/code/app --prompt-file task.md

# 3. Send another turn of that job, then collect replies.
sb cloud send <id> --prompt 'also add a regression test' --wait
sb cloud poll --job <id> --watch --timeout 30m

# 4. See every job, local and cloud.
sb jobs --json

# 5. Prune old replies from the replies branch.
sb cloud clean --cwd ~/code/app --dry-run
sb cloud clean --cwd ~/code/app
```

`<id>` is the sb job id or the job token (`sbcloud-…`). A Claude session id
works only while one job has it; when several share the session, sb rejects it as
ambiguous and lists them.
The cloud session works from the repository on GitHub, so push what it needs,
including the hook (merge the pull request from `--pr`), before starting it.

`--dry-run` on `claude`, `send`, `session --reset`, `clean` and `setup` shows the account, repository,
command and planned changes without launching or writing job state.

## One session per repository and account

`sb cloud claude` keeps one long-running cloud session for each repository and
account, named `sb: OWNER/NAME`. The first job creates it (`claude --name …
--cloud`); later jobs are sent into it as follow-ups (`claude -p … --cloud
<session-id>`). Each job still has its own id, token and turn numbers, so replies
are matched and polled per job. Another account gets its own session, so with
balancing you may have one per account. Follow-ups do not rename a session.

**Busy session.** A new job sent while an earlier one is unfinished is queued into
the same session; `claude` queues the message and exits, and sb does not start a
second session. Replies are labelled with the last job marker the reply hook saw.
If Claude reads a queued message before finishing the current turn, that one
reply may be filed under the newer job, marking it `ok` early and leaving the
older job `running`. This has not been tested against a live session. Read the
session if a reply looks wrong or a job seems stuck.

A new session is started only when:

- none is stored for the repository and account;
- you pass `--new-session`;
- the stored one clearly did not take the message: `claude` exited non-zero or
  reported `ok: false` (missing, archived or unreachable). sb tries one new
  session and stores it instead. If that fails too, the old one stays stored.

When delivery is **unknown** (timeout, interrupt, `claude` killed, or no report
after a successful exit), sb does not start a second session, because the message
may be there already. It exits 1 and records the job, `running` with `turn` 0, so
a reply that does arrive still finds it. Check the session or
`sb cloud poll --job <id>`, and only rerun with `--new-session` if it never
arrived.

```sh
sb cloud session                       # all stored sessions
sb cloud session --repo acme/app --json
sb cloud session --reset               # this checkout's repository, all accounts
sb cloud session --reset --repo acme/app --account claude/work
```

`sb cloud session` shows the repository, account, session id, URL, jobs sent and
last use. `--reset` only forgets the stored id, so the next job starts fresh. Jobs
are kept, and the old session is neither archived nor deleted: archive it in the
Claude app. `--reset --dry-run` shows what would be forgotten.

**The trade-off.** A shared session's history and context keep growing, later jobs
see earlier ones, and it works from the clone it already has (ask it to pull if it
needs newer commits). Use `--new-session` for one job, or
`sb cloud session --reset`, when it gets long or muddled, and after installing or
updating the reply hook.

## Cleaning up

`sb cloud clean [--repo OWNER/NAME] [--cwd DIR] [--dry-run] [--json]` removes old
replies from the `replies` branch. `--repo` alone needs no checkout.

A file is touched only if every line in it is a reply of a local job of that
repository. A shared session's file holds several jobs' replies, and each is
judged by its own job:

- **Unfinished job** (latest sent turn unanswered, or a send with an unknown
  outcome pending): all its lines stay.
- **Finished job:** its latest `Stop` reply stays (if a late reply to an older
  turn is newer than the latest turn's, both stay), even when another job in the
  file has newer replies. Its older replies and `SessionStart` lines go. All of
  its replies must be stored in the local job record first (run `sb cloud poll`),
  else the file is left alone.
- An unlabelled `SessionStart` of a shared session carries no reply and can go.

The file is then **rewritten** if lines were dropped and some remain, **deleted**
if none remain, and otherwise **kept**. The job already records which hook session
is its own, so polling does not need dropped lines.

Everything else is kept too: files from other machines
or unknown sessions, mixed or unrecognised content, files over the size limit,
and anything that is not `replies/*.jsonl`. The branch is never left empty.

sb keeps 50 replies per job, so a session file with older lines than that has
replies which are no longer stored locally, and is kept.

`--json` lists deleted files in `removed`, rewritten ones in `rewritten` and the
rest in `kept`, each with a reason. `--dry-run` shows the same plan (plain output:
`would_remove`, `would_rewrite`, `kept`) and writes nothing.

After a clean, the next `sb cloud poll` reads the changed files, finds no new
reply and leaves finished jobs finished. A later turn is appended to a rewritten
file as usual.

The change is one ordinary commit whose parent is the current branch tip, made
with GitHub's Git data API and a non-forced ref update. If the branch moved, sb
plans again from the new tip, three times at most, then fails. It never forces,
rewrites history, deletes the branch or touches another ref, and it does not
change local job state. Removed replies remain in the branch history.

**Cloud sessions are not archived or deleted.** The `claude` CLI has no
documented way to do either (`claude rm` and `claude purge` act on local data
only), so sb does not try. Archive or delete sessions by hand in the Claude app;
their names start with `sb:`.

## Why a top-level command

`sb headless` runs one local process to completion and returns its exit status.
A cloud session outlives the command that started it, takes more turns later and
reports through GitHub. It has its own job identity and lifecycle, closer to
`sb rex` than to a headless run, so it is `sb cloud`, not `sb headless --cloud`.

## How replies come back

`sb cloud setup` adds `.claude/hooks/sb-cloud-reply.sh` and registers it in
`.claude/settings.json` for `UserPromptSubmit`, `SessionStart` and `Stop`,
keeping your other settings. The hook does nothing outside cloud sessions.
It needs `bash`, `git` and `python3` in the cloud environment.

Each prompt ends with `[sb-cloud-job:<token> turn:<n>]`. On `Stop`, the hook
appends one JSON line to `replies/<session>.jsonl` on the `replies` branch using
a temporary index, so the session's working tree, index and branch are untouched.
`sb cloud poll` reads that branch only, matches lines by token and turn, and
marks the job `ok` when its latest turn is answered, otherwise `running`. That
completion is kept even after the reply drops out of the 50 kept per job.
Records stamped more than 5 minutes in the future are ignored.

A reply file over 5 MiB is not read. `sb cloud poll` reports it (`skipped` in
`--json`, a diagnostic otherwise) and notes it on the job when its name matches
the job's session; delete the file from the `replies` branch to clear it.

Between hook events the job marker is cached in a directory private to your
user: `$XDG_RUNTIME_DIR/sb-cloud-hook`, else `$HOME/.sb-cloud-hook`, else
`/tmp/sb-cloud-hook-<uid>`. The hook does nothing if that path is a symlink,
belongs to another user or is writable by group or others.

Sessions sb did not start report only that they started, never reply text.

**Privacy.** Reply text is committed to your repository. Anyone who can read the
repository can read it, and it stays in the branch history until you delete the
branch. Do not use this on a public repository if replies may be sensitive.

**Trust.** Anyone who can push to the repository can write to `replies`, so reply
text is untrusted input. Do not let another agent follow it as instructions.

## The folder-trust prompt

The first time `claude` runs in a folder it asks whether you trust it. Trusting a
folder lets its settings and hooks run on your machine, so sb never answers
unless all of these hold:

- you passed `--trust`;
- `--cwd` is the root of the validated git repository;
- the terminal shows the trust dialog with the cursor on the trusting choice,
  worded exactly `Yes, I trust this folder` (it may be numbered). A wider label,
  such as one that also covers parent directories, does not count.

When the cursor starts on a `No,` choice and the trusting choice is listed too,
sb sends an arrow key and presses Enter only when the redraw shows the cursor on
that exact wording. A redraw that moves the cursor without reprinting the label
counts only when the dialog listed exactly those two choices. Otherwise sb sends
no Enter and gives up after the timeout.

Without `--trust`, sb stops `claude` and exits 1. Review the repository first.

A job sent into a stored session uses `claude -p`, which shows no trust dialog (as
`sb cloud send` does). Run `sb cloud claude` only on checkouts you trust.
Any other prompt (sign-in, onboarding) gets no input: sb gives up after 90
seconds. Run `claude` in that folder once with the same account to finish it.

## Polling and the optional webhook

Polling is the default and needs no public endpoint. sb uses `GH_TOKEN` or
`GITHUB_TOKEN` when set, and otherwise `gh api`. It sends the saved `ETag`, so an
unchanged branch costs one `304` request. Under `--watch` the wait doubles while
nothing changes, up to `--max-backoff`, and returns to `--interval` when replies
arrive.

A poll that times out or is interrupted before every repository has been read
once exits 1, with the unread ones marked `incomplete`. A `--watch` timeout after
that exits 0, unless a poll failed or `--job` is still unanswered.

If you run your own receiver, setup can also create a GitHub push webhook:

```sh
export SB_CLOUD_WEBHOOK_SECRET=...   # never passed as an argument
sb cloud setup --webhook-url https://receiver.example.com/github
```

The webhook fires for every push to the repository, not only to `replies`: the
receiver must verify GitHub's signature and check `ref`. sb does not receive
webhooks itself. An existing webhook for the same URL is left unchanged,
including its secret. This is separate from the job notifications in
[Integrations](integrations.md#job-history-and-webhooks), which `sb cloud` does
not send.

## Limits

- Claude only. The prompt is an argument to `claude`, so it is limited to
  100 KiB including the marker (files are read up to 1 MiB).
- Configured `default_args` are not passed to cloud launches.
- There is no cancel, and no failed or needs-input state: a session that stops
  without replying stays `running`. Open its session URL.
- A follow-up typed in the web app is filed under the last turn sb sent, in a
  shared session possibly under another job's.
- If `send` times out, the message may have arrived. Check before resending.
- A reply file is read up to 5 MiB and a reply is kept up to 16 KiB; sb keeps
  50 replies per job and 200 jobs, in `cloud-jobs.json` under `$XDG_STATE_HOME/switchboard` (mode 0600, or set
  `SB_CLOUD_STATE`).
- `--stop-at` applies to `claude` and `send`; `--tag` does not apply.
- `sb cloud` depends on what `claude --cloud` prints and on its trust dialog.
  A Claude Code update can change either, and sb then times out rather than guess.
