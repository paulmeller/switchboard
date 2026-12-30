# Headless runs, council, critic and exit codes

[Back to the README](../README.md)

## Headless runs

```sh
sb headless codex --cwd ~/code/app --prompt-file task.md --yes
sb headless claude personal --prompt-file - --model sonnet < task.md
sb --dry-run --no-log headless grok --prompt-file task.md   # print, do not run
```

The same flags work for `claude`, `codex`, `agy` and `grok`; `sb` translates
them into each CLI's own non-interactive options. `--yes` adds the tool's
permission or sandbox bypass flags, so use it only where that is acceptable.

Without `--yes`, `sb` adds no bypass flag, and it runs Antigravity with
`--mode plan`, overriding any `--mode` in `default_args`. Otherwise agy's print
mode can write files without asking.
Claude, Codex and Grok still apply their own defaults and settings, so this is
**not a guaranteed read-only mode**: your tool settings and an account's
`default_args` still apply and can allow writes. In a smoke test asking each
tool to write a file in an empty repository (codex-cli 0.163.0, Claude Code
2.1.346): Claude and Codex did not write it and Grok reported that it needed
approval. With agy 1.5.30, `--mode plan` denied file writes, edits and shell
commands, while `--sandbox` did not; agy warns that `--mode plan` has no effect
while slash command expansion is disabled, but the denials still happened. A
refused action may exit `0`, so the exit status does not show it.

Outside a git repository, `sb headless codex` without `--yes` exits `2` before
launch, even in `--dry-run`, unless the account's `default_args` skip the check. Pass
`--yes` (which adds `--skip-git-repo-check` along with the bypass flag) or run
inside a repository.

Without a profile the account is chosen
and fails over within the family (between Codex accounts only with
`codex_account_hop = true`). `sb exec 'task'` remains the way to let `sb`
choose the family too.

## Retrying launches and targeting a machine

Use `--client-request-id=build:42` on `sb exec` or `sb rex run`, or pass
`clientRequestId` to MCP `sb_exec`. IDs allow 1–128 ASCII letters, digits and
`._:-`. Retries wait for an active run and replay its output and exit code.
A detached Rex retry returns the original launch. A conflicting request exits
2. If the earlier run left an unfinished record, sb exits 1 without relaunching.
One refusal is not replayed: if `--stop-at` refused before anything launched and
an account's usage was unknown (even if others were over the limit), a retry
with the same ID reads usage again. That retry must pass `--stop-at` at the
refused value or lower; without it, or with a higher one, sb exits 2, launches
nothing and keeps the record. A lower value that is refused the same way becomes
the new cap. MCP `sb_exec` cannot pass `--stop-at`, so retry from the CLI. Once a
run launches, its result is what replays.

Use `--machine=NAME` (MCP `machine`) to require `local`, the OS hostname or
its short name, ignoring case. Empty means local. Remote dispatch is unavailable,
so any other target fails before routing or contacting Rex.

Keep the task, account pin and machine unchanged. Rex compares repo, job,
working directory, stdin path, detach mode, command arguments and machine. Exec and Rex
have separate ID namespaces. Dry runs leave request records untouched.

Records persist in `requests/` under the Switchboard state directory (mode
0600 per file). Request fingerprints are hashes. Replayed output can contain
sensitive text, including prompts echoed by tools. Each stream retains its
first 4 MiB and replay warns on truncation. Removing records removes retry
protection.

## Compare replies with `sb council`

Run one prompt in parallel across Claude, Codex and Antigravity by default.
Use `--members` to choose tools or pin accounts. Results follow member order.

```sh
sb council 'Review the staged diff for regressions'
sb --dry-run council --members codex/work,grok 'Review the migration'
sb --json council --members codex,agy --timeout 90s --schema review.json --prompt-file task.md
```

Dry runs hide the prompt and use local information only. Each live member
gets a private scratch directory that sb removes afterward. Members share
`--cwd`, so changes to the working tree persist. The default timeout is 2m
per member.

`--schema` checks replies against a JSON Schema subset (types, object and
array rules, length and numeric bounds, enum, const, anyOf and oneOf).
Other keywords are ignored. Inspect each member's `status`, `parsed` and
`schema_errors` in JSON. Exit 0 means at least one succeeded, 1 means all
attempts failed or cleanup failed, 2 means invalid input and 3 means no
eligible account.

## Build and review with `sb critic`

```sh
sb critic --lead codex --critic claude/work --prompt-file task.md --cwd . --max-rounds 2 --json
```

The lead works in the shared directory. The critic reviews the task, lead
output and workspace. An `approve` verdict ends the run. On `revise`, the
lead gets the summary and issues if another round remains. Set `--max-rounds`
to 1 or 2 (default 2).

Both roles accept a family or `family/profile`. Use `--lead-model` and
`--critic-model` to override models, or `--prompt-file -` to read stdin.
`--dry-run` previews both commands with the prompt hidden. The reviewer is
asked to avoid edits. This is not enforced, and `--yes` enables permission
or sandbox bypass flags for both tools.

`--plain` prints a summary and final output. For an actual run, `--json`
returns `schema_version`, `status`, `approved`, `lead_account`, `critic_account`,
`max_rounds`, `rounds_completed`, `final_output`, `final_verdict`, the `rounds`
history and an optional `error`. Exit 0 means `approved` or a successful
preview. Exit 1 still returns the result for `max_rounds_reached`,
`lead_failed` or `critic_failed`. Invalid input or config exits 2 and no
eligible account exits 3.

## Machine Output & Exit Codes

Every reporting command supports `--json` (one JSON document on stdout) and
`--plain` (stable tab-separated fields), honors `NO_COLOR` / `TERM=dumb`, and
never prompts (`--no-input` is accepted). Run `sb schema --json` for the full
command and JSON contract.

- `0` — success (including partial `usage` success)
- `1` — operational or all-source failure
- `2` — invalid arguments or config, or a `--model` the account does not support
- `3` — no eligible signed-in account, including none under `--stop-at`
