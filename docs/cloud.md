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
sb cloud claude work --cwd ~/code/app --prompt-file task.md \
  --ticket INB-92 --wait-slot 30m
sb cloud claude --cwd ~/code/app --prompt 'review PR 12' \
  --ticket INB-92 --role review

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

`--dry-run` on `claude`, `send`, `close`, `session --reset`, `clean` and `setup`
shows the account, repository, command and planned changes without launching or
writing job state. It does not poll, so it judges the states sb already has.

## The session pool

sb keeps up to `pool_size` (3) long-running cloud sessions for each repository and
account, named `sb: OWNER/NAME 1`, `2`, `3` by slot. A job goes into a **free**
session (`claude -p … --cloud <session-id>`), the one used last first, because one
that has been idle for long can be slow to start. With none free, sb creates one
(`claude --name … --cloud`) if the pool has room. Otherwise the pool is full: sb
creates and sends nothing and exits **4**.

A session is free only when nothing can be lost by reusing it:

- no job in it is unfinished, so two jobs never share a session at once; and
- its last turn reported a checkout with the head commit on a branch of `origin`,
  no uncommitted files, no stash, no other local branch with unpushed commits and
  no other worktree with uncommitted files or unpushed commits.

Otherwise `sb cloud session` shows it as `busy`, `holds unpushed work` or
`work state unknown`. Unknown means the turn did not report, which is always so
with the [older reply hook](#updating-the-hook). `--reuse-unknown` reuses an
unknown session anyway. Nothing makes sb reuse one that holds unpushed work, and
it keeps its slot: have it pushed (`sb cloud send <id>`), or forget it with
`sb cloud session --reset --slot N`.

**What the report cannot see:** other clones or repositories in the session,
files outside the repository, ignored files, work done after the turn ended
(background tasks, or a follow-up typed in the web app that is still running), a
branch deleted or force-pushed after the turn, and anything inside submodules
beyond what `git status` shows. A read-only review with a clean checkout and no
new commits is reported as safe.

**Roles.** `--role` (default `build`; for example `review` or `test`) keeps kinds
of work apart: a session has the role of its first job and only takes jobs of that
role, so a review never lands in the session that wrote the code. The pool size
counts all roles together.

So that builds filling the pool cannot starve reviews, a job whose role has no
session in a full pool takes the place of the longest-unused **free** session of a
role that holds more than one slot. A new session is created there; sb prints the
URL of the replaced one so that you can archive it, and keeps it if the creation
fails. Busy, starting, unpushed and unknown sessions are never taken, nor is a
role's only session. `--dry-run` shows `replaces`. While such a session is busy,
`--wait-slot` waits for it. When every other role holds one slot, sb exits 4:
pass `--new-session`, raise `pool_size` or forget a session.

**A fresh session.** `--new-session` creates one within the same limits. With room
in the pool it is simply added. With the pool full it takes the place of a session
that is not in use and holds no known unpushed work: one of its own role first,
free before unknown, the longest unused. If there is none, it exits 4. The old
session is kept if creating the new one fails.

**Limits.** An account may have `account_limit` (15) unfinished jobs across all
repositories. `--wait-slot 30m` waits, up to 24h, for room in the pool or under
this limit, polling the replies branch and locking nothing meanwhile. It fails at
once when no finishing job could make room. Several `sb` processes at once cannot
pass either limit: each takes its slot under the state file lock before running
`claude`, and the slot of a process that died is released.

```toml
[cloud]
pool_size = 3
account_limit = 15
quiet_after = "2h"
```

## Tickets

`--ticket KEY` is free text. One unfinished job per repository, ticket (ignoring
case) and role may exist, across all accounts: a second one exits **5**, naming
the job and session that hold it. So a build, a review and a test run of `INB-92`
can be open together, but not two builds. Finished and closed jobs do not block.

`--take-over 'frozen since 15:00'` closes the holder, starts the new job and
records the reason on both. **The old cloud session is not stopped: it may still
be running and could still push.** The holder stays closed even if the new launch
then fails.

## Jobs that do not answer

A job is `ok` or `running`. Extra fields say more:

- `started: false`: **not started**. The current hook reports each prompt as it
  arrives, and this job's has not. The field is absent when sb cannot know: the
  older hook, or no record yet from this repository.
- `quiet: true`: **no reply for a while**. Unfinished, with no hook record for
  `quiet_after` (2h). It stops counting against `account_limit`, but its session
  still takes no new job. A late reply makes it normal again. The hook reports
  only when a prompt arrives and when a turn ends, so a long turn looks the same
  as a frozen one.
- `closed_at`: you abandoned it. `state` is unchanged.

```sh
sb cloud close <id> --reason 'frozen since 15:00'
```

`close` is local. **sb cannot stop a cloud session**, which may still be running
and could still push. Its session is dropped from the pool, so nothing more is
sent into it; check it and archive it in the Claude app.

There is no "waiting for you" state. No Claude Code hook event is documented to
mean that reliably in a cloud session: `Notification` is not documented there,
`idle_prompt` follows any finished turn, and a question asked in plain text fires
no event of its own.

## Follow-ups and failures

`sb cloud send <id>` sends another turn into the job's own session. It exits 4 if
another unfinished job is in that session. Reopening a finished job counts against
the account limit (4) and its ticket (5).

When delivery is **unknown** (timeout, interrupt, `claude` killed, or no report
after a successful exit), sb does not start a second session, because the message
may be there already. It exits 1 and keeps the job, `running` with `turn` 0, so a
reply that does arrive still finds it, its ticket stays held and it counts
against the account. This also holds when creating a session times out. Check the
session, and only if it never arrived run `sb cloud close <id>` and start again.

When a pooled session clearly did not take the message (`claude` exited non-zero
or reported `ok: false`: missing, archived or unreachable), sb creates one new
session in its slot. When creating a session clearly fails, no job is kept.

## Listing and forgetting sessions

```sh
sb cloud session                       # all pooled sessions
sb cloud session --repo acme/app --json
sb cloud session --reset               # this checkout's repository, all accounts
sb cloud session --reset --repo acme/app --account claude/work --slot 2
```

Each row has the slot, role, state, current or last ticket, last use and URL.
`idle` marks a session with no unfinished sb job for `quiet_after`, as a candidate
to archive in the Claude app. **That does not prove its work was pushed:** check
it first. `--reset` only forgets sessions, so that new jobs start fresh ones.
Jobs are kept, and nothing is archived or deleted.

A reused session's history and context keep growing, and it works from the clone
it already has (ask it to pull if it needs newer commits).

## Updating the hook

Run `sb cloud setup` again in each repository installed by an earlier sb, and
merge the change. Until then:

- turns report no checkout, so sessions are `work state unknown` and are not
  reused without `--reuse-unknown`;
- jobs are never shown as "not started".

A session that already exists keeps the hook in its own clone, so replace it
(`--new-session`, or `sb cloud session --reset`) to get reports.

## State and older sb

The first write by this version changes `cloud-jobs.json` so that an older sb
**refuses** it ("cannot read cloud jobs state") instead of rewriting it and losing
the new fields, or dropping unfinished jobs. That includes the older `sb jobs` and
a long-running older `sb mcp`: restart them after upgrading. Files written by the
older version load: each stored session becomes slot 1 with role `build`. Its
state is unknown until a turn reports, and a job with a turn that was never
confirmed counts as unfinished until answered or closed.

## Cleaning up

`sb cloud clean [--repo OWNER/NAME] [--cwd DIR] [--dry-run] [--json]` removes old
replies from the `replies` branch. `--repo` alone needs no checkout.

A file is touched only if every line in it is a record of a local job of that
repository. A reused session's file holds several jobs' replies, and each is
judged by its own job:

- **Unfinished job** (latest sent turn unanswered, or a send with an unknown
  outcome pending): all its lines stay.
- **Finished job:** its latest `Stop` reply stays (if a late reply to an older
  turn is newer than the latest turn's, both stay), even when another job in the
  file has newer replies. Its older replies, `SessionStart` and
  `UserPromptSubmit` lines go. All of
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

Each prompt ends with `[sb-cloud-job:<token> turn:<n>]`. On `UserPromptSubmit`
the hook appends a line saying the turn arrived, with no prompt text. On `Stop`,
it appends one JSON line to `replies/<session>.jsonl` on the `replies` branch using
a temporary index, so the session's working tree, index and branch are untouched.
`sb cloud poll` reads that branch only, matches lines by token and turn, and
marks the job `ok` when its latest turn is answered, otherwise `running`. The
`Stop` line also reports the checkout in `work`: branch, head commit, whether it
is on a branch of `origin`, and counts of uncommitted files, stashes, unpushed
branches and unsafe worktrees. No file names or content. It asks `origin` with
`git ls-remote`, and omits `work` if any of this fails. That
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
  without replying stays `running` and becomes quiet. Open its session URL.
- A follow-up typed in the web app is filed under the last turn sb sent. Until
  that turn ends, sb does not know the session is working again.
- If `send` times out, the message may have arrived. Check before resending.
- A reply file is read up to 5 MiB and a reply is kept up to 16 KiB; sb keeps
  50 replies per job and 200 jobs (unfinished ones are never dropped, so there can
  be more), in `cloud-jobs.json` under `$XDG_STATE_HOME/switchboard` (mode 0600, or set
  `SB_CLOUD_STATE`).
- `--stop-at` applies to `claude` and `send`; `--tag` does not apply.
- `sb cloud` depends on what `claude --cloud` prints and on its trust dialog.
  A Claude Code update can change either, and sb then times out rather than guess.
