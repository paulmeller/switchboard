# Cloud Claude Code jobs (`sb cloud`)

[Back to the README](../README.md).

`sb cloud` starts Claude Code sessions that run in Anthropic's cloud, sends them
follow-ups and collects their replies. It launches the genuine `claude` CLI with
the account you choose; sb is not a proxy and stores no credentials.

## Workflow

```sh
# 1. Once per repository: install the reply hook (commits and pushes it).
sb cloud setup --cwd ~/code/app --pr

# 2. Start a session. Without a profile, the Claude account is balanced.
sb cloud claude --cwd ~/code/app --prompt 'fix the flaky test' --wait
sb cloud claude work --cwd ~/code/app --prompt-file task.md

# 3. Send another turn, then collect replies.
sb cloud send <id> --prompt 'also add a regression test' --wait
sb cloud poll --job <id> --watch --timeout 30m

# 4. See every job, local and cloud.
sb jobs --json
```

`<id>` is the sb job id, the job token (`sbcloud-…`) or the Claude session id.
The cloud session works from the repository on GitHub, so push what it needs,
including the hook (merge the pull request from `--pr`), before starting it.

`--dry-run` on `claude`, `send` and `setup` shows the account, repository,
command and planned changes without launching or writing job state.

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
marks the job `ok` when its latest turn is answered, otherwise `running`.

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
- the terminal shows the trust dialog with the cursor on the trusting choice.

Without `--trust`, sb stops `claude` and exits 1. Review the repository first.
Any other prompt (sign-in, onboarding) gets no input: sb gives up after 90
seconds. Run `claude` in that folder once with the same account to finish it.

## Polling and the optional webhook

Polling is the default and needs no public endpoint. sb uses `GH_TOKEN` or
`GITHUB_TOKEN` when set, and otherwise `gh api`. It sends the saved `ETag`, so an
unchanged branch costs one `304` request. Under `--watch` the wait doubles while
nothing changes, up to `--max-backoff`, and returns to `--interval` when replies
arrive.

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
- A follow-up typed in the web app is filed under the last turn sb sent.
- If `send` times out, the message may have arrived. Check before resending.
- A reply is kept up to 16 KiB; sb keeps 50 replies per job and 200 jobs, in
  `cloud-jobs.json` under `$XDG_STATE_HOME/switchboard` (mode 0600, or set
  `SB_CLOUD_STATE`).
- `--stop-at` applies to `claude` and `send`; `--tag` does not apply.
- `sb cloud` depends on what `claude --cloud` prints and on its trust dialog.
  A Claude Code update can change either, and sb then times out rather than guess.
