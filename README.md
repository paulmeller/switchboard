# switchboard

![An octopus operator and robot agents, including Grok Bot, plugging cables into a vintage telephone switchboard](docs/banner.jpg)

[![ci](https://github.com/paulmeller/switchboard/actions/workflows/ci.yml/badge.svg)](https://github.com/paulmeller/switchboard/actions/workflows/ci.yml)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

**Stripe requests across your AI coding subscriptions.**

If you juggle multiple Claude, Codex, and Antigravity subscriptions, `sb`
stripes requests across them — sending each task to the right CLI and the
account with the most headroom (or quota about to reset), using the genuine
tools directly. It stores no credentials, proxies no traffic, and never
equates a login with available credits. Linux and macOS are supported.

```sh
sb 'fix the flaky parser test'    # pick family + least-used account and run interactively
sb exec 'implement the parser'    # stripe headlessly onto a sub (claude -p / codex exec / agy --print)
sb claude                         # balance Claude accounts by headroom
sb codex personal -- --version    # pin codex/personal and pass args through
```

---

## Install

**Homebrew** (macOS / Linux):

```sh
brew install paulmeller/tap/switchboard
```

**With Go (from a local clone):**

```sh
go install ./cmd/sb
```

**From source:**

```sh
git clone https://github.com/paulmeller/switchboard.git
cd switchboard
make ci          # builds ./build/sb (Linux/macOS)
make darwin      # cross-builds darwin/arm64
```

You also need the genuine CLIs you plan to launch (`claude`, `codex`, `agy`)
installed on your `PATH` and signed in through their own flows.

## Quick Start

Check what's installed and visible to `sb`:

```sh
sb doctor
sb status
sb usage
```

Launch a specific tool (auto-selecting the best signed-in account in that
family, or pinning one):

```sh
sb claude
sb claude work -- --model sonnet
sb codex personal
sb agy
```

Or give `sb` a task and let it route to the best family and account:

```sh
sb --dry-run 'refactor the config parser'
sb 'implement the parser'
```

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

## Use sb as an ACP agent

Run `sb acp` as an ACP (Agent Client Protocol) agent for any client that
speaks ACP. Each prompt is routed through the same
headless execution, account selection, cooldowns and handoff as `sb exec`.
Example: Zed, `settings.json` ([Custom Agents](https://zed.dev/docs/ai/external-agents)):

```json
{"agent_servers": {"switchboard": {"type": "custom", "command": "sb", "args": ["acp"], "env": {}}}}
```

In Zed, use the full path to `sb` if it is not on Zed's PATH, and Zed's
`dev: open acp logs` command helps debug. `mcpServers` supplied by the client are ignored.
`--config`, `--no-log`, `--account`, and `SB_ACCOUNT` apply; `--dry-run` is
rejected. Requests before initialization are accepted. A failed routed run returns a JSON-RPC error -32603 with a safe sb reason
([ACP errors](https://agentclientprotocol.com/protocol/v1/error): the receiver failed unexpectedly).
Child failures name the final account and exit code. A fixed Codex trusted-directory
hint appears only when the child's stderr contains a known refusal; otherwise the
message points to sb's stderr log. Replay keeps failed prompts without their replies
and drops cancelled turns. Cancellation and client disconnect stop child process
groups; disconnect exits 0 after cleanup. SIGINT, SIGTERM and SIGHUP also stop
process groups and exit with 128 plus the signal number. Requests are limited to
32 MiB per line; oversized lines receive -32600 and serving continues. A second
prompt on a busy session receives -32602 with a session busy message. An unknown
session receives -32002 "session not found" with the requested `sessionId` in error data.

**Limitations (spike)**

- Text only; no tool calls, diffs, plans, permissions, client filesystem or terminal.
- No session/load, authentication, modes, or MCP server passthrough.
- Each turn is a fresh routed run with bounded replayed context, not a resumed CLI session.
- No streaming of tool activity. Output is whatever the CLI prints in headless
  mode; some CLIs print little until the end, so chunks can arrive late or in one piece.
- One prompt at a time per session.

## Local MCP connector on macOS (Grok Bot)

Install Switchboard and find the executable.

```sh
brew install paulmeller/tap/switchboard
which sb
```

GUI apps may not inherit your shell's PATH. Use the absolute path from
`which sb` when adding a local stdio MCP connector in Grok Bot. Homebrew
typically uses `/opt/homebrew/bin/sb` on Apple Silicon and `/usr/local/bin/sb`
on Intel. The client starts the server, so you don't need launchd.

```json
{
  "mcpServers": {
    "switchboard": {
      "command": "/opt/homebrew/bin/sb",
      "args": ["mcp"]
    }
  }
}
```

For a custom config, use `"args": ["--config", "/absolute/path/config.toml", "mcp"]`.
Make sure the connector's PATH also includes the provider CLIs you use.

Check the config and handshake offline, or probe stdio directly.

```sh
/opt/homebrew/bin/sb mcp check
sb mcp check --json
printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}' | /opt/homebrew/bin/sb mcp
```

The check doesn't launch provider CLIs or verify account access. While serving,
stdout carries only newline-delimited JSON-RPC. Server logs and diagnostics go
to stderr.

| Tool | Permission | What it does |
| --- | --- | --- |
| `sb_route` | Read-only | Previews routing without logging. A configured classifier with a key can receive the task text. |
| `sb_status` | Read-only | Checks login, cooldowns and quota. |
| `sb_jobs` | Read-only | Lists local exec, headless and Rex job states without contacting providers. |
| `sb_usage` | Read-only | Reads provider quota where available. |
| `sb_council` | Write | Runs the prompt on several coding CLIs in parallel; members can change the shared working directory. |
| `sb_exec` | Write | Runs a coding CLI that can edit files and execute commands. |
| `sb_cooldown` | Write | Sets a local cooldown. Repeating the call can extend it. |

For read-only access, allow only `sb_route`, `sb_status`, `sb_usage` and `sb_jobs` in
per-connector permissions. `sb_jobs` reads local state only; the others can contact providers. Status and usage
may refresh local caches and history. Login alone doesn't establish remaining
credits.

## Profiles & Accounts

Declare your accounts in `$XDG_CONFIG_HOME/switchboard/config.toml` (default
`~/.config/switchboard/config.toml` — see
[config.example.toml](config.example.toml)). Each tool isolates profiles using
its own native mechanism — `sb` never reads or writes credential files:

| Tool | Account ID | How profiles isolate |
|---|---|---|
| `claude` | `claude/<name>` | `config_dir` -> `CLAUDE_CONFIG_DIR`, or `token_env` -> `CLAUDE_CODE_OAUTH_TOKEN` (strips `ANTHROPIC_API_KEY`) |
| `codex` | `codex/<name>` | `home` -> `CODEX_HOME` (defaults to `~/.codex-<name>`) |
| `agy` | `agy/<name>` | `home` -> isolated `HOME` + `XDG_*` dirs (or process `HOME` if omitted) |
| `grok` | `grok/<name>` | `home` -> isolated `HOME` + `XDG_*` dirs (or process `HOME` if omitted) |

**Finding `grok`:** `sb` uses the `grok` on `PATH`; if there is none, it looks
for an executable `grok` (or `grok.exe`) in `$GROK_HOME/bin`, then in
`.grok/bin` under the account's `home`, then under your home (normally
`~/.grok/bin/grok`). Status, doctor, launches and usage all follow this order. Other tools must be on `PATH`.

**Grok usage:** `sb` asks the Grok CLI itself, through `grok agent --no-leader
stdio` and the billing request behind Grok's own `/usage`. No prompt is sent and
no background service is needed or started. The weekly allowance fills
`weekly_used_pct` and `weekly_resets_at`, cached like Claude usage. That request
is an extension of the CLI rather than a documented contract, so a Grok release
can break it; the row then shows an error and null quota, never a guess.

```toml
[[tool_accounts]]
id = "claude/client"
label = "Claude (client)"
plan = "Max"
token_env = "CLAUDE_OAUTH_TOKEN_CLIENT"   # or config_dir = "~/.claude-client"

[[tool_accounts]]
id = "codex/client"
label = "Codex (client)"
plan = "Pro"
home = "~/.codex-client"

[[tool_accounts]]
id = "agy/work"
label = "Antigravity (work)"

[[tool_accounts]]
id = "agy/second"
label = "Antigravity (second)"
home = "~/profiles/agy-second"
quota_pool = "shared-pool-id"
```

- **With no `[[tool_accounts]]` for a tool**, `sb` falls back to implicit
  defaults (`claude/{work,personal}` using `CLAUDE_OAUTH_TOKEN_1`/`2`,
  `codex/{work,personal}` using `~/.codex` / `~/.codex-personal`, and
  `agy/personal`). Declaring any entry for a tool replaces its defaults.
- **Custom `claude` profiles** require either `config_dir` (isolated sign-in
  directory) or `token_env` (name of an exported env var).
- **Custom `codex` profiles** accept `home` (defaulting to
  `~/.codex-<profile>`).
- **Signing in:** Run `sb login <tool>/<profile>` (e.g. `sb login claude/client`,
  `sb login codex/client`, `sb login agy/second`) to create the profile's
  isolated directory and launch the genuine CLI's own login flow (`claude auth
  login`, `codex login`, or `agy`). For `claude`, the profile must use
  `config_dir`.
- **Claude usage (live):** for `claude/work`, `claude/personal` and any
  `claude/*` entry with `config_dir`, `sb usage` and routing run
  `claude -p /usage --output-format json` with that account's
  `CLAUDE_CONFIG_DIR`. `/usage` is a built-in slash command that Claude Code
  handles locally (no model turn); `sb` sends no other text, never passes
  `--bare`, and runs it from `/` so no project settings or hooks load. Defaults
  use `~/.local/share/claude-usage/{work,personal}` as the config directory; a
  missing directory is reported, not created. There is no implicit `claude/plain`; every Claude account is a named profile.
  `token_env`-only entries other than `work`/`personal` stay login-only,
  as other entries without an isolated directory.
  - Reported: weekly (all models) and 5-hour (`Current session`) usage and
    resets; the Fable weekly window is in `extra.fable_weekly_used_pct` /
    `extra.fable_weekly_resets_at`, other models in `extra.weekly_by_model`.
  - **No 5-hour limit:** when `/usage` has no session line (Ultra), the
    `five_hour_*` fields stay `null`, `extra.five_hour_window` is `"none"`
    (otherwise `"limited"`), and text output shows `five_hour=none (Ultra)`.
    Routing applies no 5-hour constraint.
  - **Cache:** successful reads are cached per account in
    `$XDG_STATE_HOME/switchboard/claude-usage-cache-<profile>.json` (mode 0600,
    normalized values only) for `claude_usage_cache_ttl` (default `"3m"`; `"0s"`
    disables). Cached rows say so in `source` and add
    `extra.cache_age_seconds`. `--dry-run` and `classify` never write it.
    Routing's `usage_cache_ttl` cache applies on top.
  - The output is human-readable text, so a Claude Code release can change it.
    A failed or unrecognized read is named in the row's `error`.
- **Claude `statusLine` fallback:** if the live read fails, `sb` uses the last
  statusline snapshot. To record snapshots, add
  `"statusLine": {"type": "command", "command": "sb statusline"}` to the
  account's `settings.json`. Without a resolvable named profile
  (`SB_ACTIVE_ACCOUNT`, matching `CLAUDE_CONFIG_DIR` or an argument) it records
  nothing and exits 0, so the status line never fails. `SB_ACCOUNT` does not
  select the profile; an explicit `--account claude/<profile>` does.
- **Antigravity (`agy`)** uses one implicit `agy/personal` until you declare any
  `agy/...` entries. Accounts sharing a `quota_pool` share one allowance:
  automatic selection only ever considers the first configured member, so `sb`
  never hops to another pooled account for extra capacity.

### Per-account default flags

Account entries can set `default_args = ["-c", "model_reasoning_effort=high"]`.
Defaults precede launch arguments. A user flag overrides a default with the same
name, including `--flag=value`; for Codex `-c` and `--config`, the key before
`=` determines whether the flags match. Informational calls and status, usage and login probes skip defaults. Each account
accepts at most 16 nonempty strings, each at most 256 bytes, without NUL or
newlines.

```toml
[[tool_accounts]]
id = "codex/work"
default_args = ["-c", "model_reasoning_effort=high"]
```

## `sb rex`: one Rex session per repo

Each repo gets exactly one Rex session named by its lowercase slug; every job is
a named window inside it, teeing to `<log root>/<repo>/<job>.log`. A window whose
command exits 0 is closed; a failed one stays open until reviewed or reaped
(default 24h). Sessions are never destroyed. Rex labels are not unique, so
session/window/block IDs from `--json` are stored in a state file.

```sh
sb rex run --repo SLUG --job NAME [--cwd DIR] [--stdin FILE] [--detach] [--keep-failed 24h] -- CMD...
sb rex reap [--failed-ttl 24h]      # settle running jobs, close ok/expired windows
sb rex ls [--repo SLUG] [--json|--plain]
sb rex close --repo SLUG --job NAME [--force]
sb rex fold --repo SLUG --from OLD_SESSION --as NAME [--allow-running] [--kill-source]
```

One `CMD` argument is a shell snippet; several are shell-quoted. `sb rex run`
exits with the command's exit code (clamped to 125) and logs a `rex_job` decision
record containing only an argv hash (never the command text); use `--no-log` to skip.

Settings resolve as env var > `[rex]` in the sb config > built-in default:

| Setting | Env var | `[rex]` key | Default |
| --- | --- | --- | --- |
| Rex server (URL or host) | `SB_REX_SERVER` | `server` | none (required) |
| State file | `SB_REX_STATE` | `state` | `$HOME/.local/state/switchboard/rex-sessions.json` |
| Job log root | `SB_REX_LOG_ROOT` | `log_root` | `$HOME/rex-logs` |
| Rex binary | `SB_REX_BIN` | env only | `rex` on PATH |

```toml
[rex]
server = "https://rex.example.test"   # placeholder; use your own server
state = "~/.local/state/switchboard/rex-sessions.json"  # absolute or ~/
log_root = "~/rex-logs"
```

There is no built-in server. With none set, `run`, `reap`, `close` and `fold`
exit 2 before any side effect; `--dry-run` shows the plan with server `<unset>`,
and `ls` prints recorded state only (note on stderr). Read-only Rex calls
(`ls`, `window ls`, `block ls`, bounded `wait --for`) retry up to 3 times, 300ms
apart; mutating calls are never retried.


## Job history and webhooks

```sh
sb jobs --json --repo myrepo --state failed --limit 10
sb jobs --json --updated-since 2026-01-01T00:00:00Z
```

`sb jobs --json` and MCP `sb_jobs` read the latest 200 local exec/headless
records (`jobs.json` in the state directory, overridable with `SB_JOBS_STATE`)
and current Rex state without contacting any service. They return `{"jobs":[...]}`
with `id`, `repo`, `job`, `state`, `updated_at`, nullable `exit_code` and `summary`.
Local runs use the working directory basename and tag or command name.
Results sort newest first, then by ascending ID. MCP accepts `repo`, `state`,
positive `limit` and `updated_since`. The time bound is exclusive and requires
RFC3339 (invalid values give CLI exit 2 or MCP error -32602).

Set `[webhook]` in config.example.toml's format, `SB_WEBHOOK_URL` or
`--webhook-url` to enable one best-effort JSON POST when `sb exec`, `sb headless`,
`sb rex run` or `sb rex reap` settles a job. Configure detached jobs on **reap**.
Dry runs send nothing. The timeout defaults to 5s (`SB_WEBHOOK_TIMEOUT`, max
30s). Delivery failures leave the job exit code unchanged.

The body adds `kind` (exec, headless or rex) and `event` to the job fields.
States `ok`, `failed` and `needs_input` map to `job.finished`, `job.failed` and
`job.needs_input`. The last is inferred from approval, login or input prompts
on nonzero exit. Headers include `X-Switchboard-Event` and
`X-Switchboard-Timestamp` (Unix seconds). With a nonempty `SB_WEBHOOK_SECRET`
(or the variable named by `secret_env` or `--webhook-secret-env`),
`X-Switchboard-Signature-256` is `sha256=` followed by the lowercase hex
HMAC-SHA256 of the raw body. Without a key, delivery is unsigned.

## Routing, Quota Balancing & Cooldowns

1. **Pins win immediately:** `--account tool/profile` > `SB_ACCOUNT` > TOML
   `pin` (and positional `sb <tool> <profile>`) bypasses ranking and targets
   that exact account.
2. **Family selection (for task prompts):** Deterministic substring `[[rules]]`
   and `default` run first, or an optional external classifier (`[classifier]`,
   supporting `typesafe`, `ai-gateway`, or `off`) if a key is configured.
   > **Note:** When a classifier key is configured, `sb <task>`, `sb run`,
   > `sb --dry-run <task>`, and `sb classify` send task text to the configured
   > classifier endpoint. `status`, `doctor`, and `usage` never do.
3. **Account ranking:** Within the selected family, signed-in accounts outside
   cooldown are ranked by remaining headroom:
   - Under-cap accounts with expiring quota (`harvest_window_hours`) come first
     so unused capacity isn't wasted.
   - Next come under-cap accounts ordered by most remaining headroom, then
     unknown-usage accounts; exhausted accounts are excluded.
   - Exhausted/unavailable flat-rate subscriptions (`claude`, `codex`, `agy`)
     never fall back to metered `grok` unless `allow_metered_fallback = true`
     or `grok` is explicitly selected.
   - Another Codex account does not stand in for a limited first (primary) one
     unless `codex_account_hop = true` (see [Mid-task handoff](#mid-task-handoff)).
4. **Headless & Grokbot MCP integration:**
   - `sb exec "<task>"` runs the selected CLI non-interactively (`claude -p`,
     `codex exec`, `agy --print`, or `grok -p`) so scripts and orchestrators
     can stripe work across your flat-rate subscriptions instead of burning
     metered API tokens.
   - `sb mcp` serves [local stdio MCP tools](#local-mcp-connector-on-macos-grok-bot),
     including `sb_council` and `sb_jobs`. Run `sb mcp check` to verify the configuration and handshake.
5. **Cooldowns:** cooled accounts are skipped by automatic selection. `sb` sets
   them itself when a launch hits a limit (below).
6. **Handoff:** a headless job that hits a limit continues on the next account
   (see [Mid-task handoff](#mid-task-handoff)).

### Account health

`sb status` shows whether each account can run now, not only whether it is
signed in: `ok`, `cooldown (reason) until ...`, `out of credits`, `signed out`
or `unknown`. `ok` needs a quota reading
below `usage_exhausted_pct` (default 95) on every known window. JSON adds `health`,
`health_reason` and `health_until`; plain rows end `health=<value>`. Codex's own
account state (credits depleted, spend cap, usage not allowed) marks an account
out of credits even when its percentages look fine.

Launches without a terminal that hit a limit retry on the next account of the
same family, unless you pinned one (`--account` or `sb codex work`); Codex accounts
stand in for each other only with `codex_account_hop = true`. Interactive
sessions are never restarted; the next launch skips the limited account.

Results are cached for `status_cache_ttl` (default 2 minutes), so a repeat
call returns immediately with `cached: true` and `cache_age_seconds`;
`sb status --refresh` probes again. Each account also shows the quota left
(`remaining_pct` and the window percentages and resets in JSON). Cooldowns are
always read live.

### Headless runs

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

### Retrying launches and targeting a machine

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

### Build and review with `sb critic`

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

### Guardrails: `--stop-at`, `--tag`, `--watch`

sb's own flags go **before** the tool name.

```sh
sb --stop-at 97 codex -- exec 'fix the tests'   # skip Codex accounts at 97% or more
sb --stop-at 90% exec 'implement the parser'    # same, for a routed headless run
sb --tag review-42 exec 'review the branch'     # record who ran it and what it used
sb usage --by-tag                               # per-tag, per-account totals
sb usage --watch --interval 5m --alert-at 90    # until Ctrl-C
```

- `--stop-at` checks the higher of the weekly and 5-hour windows before a launch
  and replaces `usage_exhausted_pct` for that run. A pinned account over the
  threshold is refused. Nothing left exits `3`. A job already running is not
  stopped.
- **Unknown usage does not launch under `--stop-at`:** an account with neither
  window known is skipped, or refused if pinned. This includes any account whose
  usage sb cannot read, such as a Claude account with no `config_dir` (other than
  `work`/`personal`) and no statusline snapshot, or a Grok plan that is not
  billed weekly. Check with `sb usage`; drop `--stop-at` to run such an account.
  Each usage read gets at least the 5 seconds `sb usage` allows (2 without the
  flag for Codex; Claude, Antigravity and Grok keep their longer limits).
  `council` and `critic` dry runs read only cached usage, so run
  `sb status --refresh` first.
- `--tag` reads the account's usage before and after each run (a few extra
  seconds). The change is account-wide, so parallel work counts too, and
  whole-percent sources show small runs as 0. Only tag, account, times, exit code
  and percentages are stored.

### Models

```sh
sb models codex work
sb models claude --json
```

Codex, Grok and Antigravity lists are read live from the CLI. Claude has no
listing command, so its list is maintained in `sb` and labelled `static`. Set
`models = ["..."]` on a `[[tool_accounts]]` entry to replace a list. A launch
asking for a model that a live or configured list lacks fails fast with exit `2`
and the supported names; `--no-model-check` skips that.

### Reading `sb usage`

- Default `sb usage` and `sb status` output is a human table. Agents and scripts
  must use `--json` for stable fields or `--plain` for stable tab-separated rows;
  do not parse the aligned table, whose spacing and wording may change.
- Usage columns are Tool, Account, Used this week, Used 5h, Status, Last read,
  Burn/h, Stop at, Domain and Note. Percentages are **used**, not left; unknown values show `-`.
  Status is available, exhausted, cooldown or unavailable. Stale last-good values
  retain their status and show their read time; cooldown takes precedence over
  exhaustion, stale readings and source errors.
- Status columns are Tool, Account, Health, Login, Cooldown, Domain and Note.
  Login does not imply usable credits.
- Plain usage rows retain `weekly=used:<pct>`, `five_hour=used:<pct>` and
  `domain=<domain>` labels (`null` when unknown), followed by `burn=` and
  `stop=`, or `five_hour=none (Ultra)`.
  Plain status rows include the diagnostic, cooldown and `domain=` labels.
- Exhausted accounts are excluded from automatic selection; pins still work.
- Each launch prints `sb: using <account>` on stderr.
- A headless run that fails on a limit before any stdout sets a cooldown and retries the original prompt on the next eligible account. Pins never hop, and other Codex accounts are not used unless `codex_account_hop = true`.

- Burn/h and plain `burn=` show percentage points per hour for the binding window
  and Stop at and plain `stop=` show Sydney time at the configured exhaustion threshold.
  JSON exposes `burn_pct_per_hour`, `burn_window`, and `reaches_stop_at` (null
  when unknown). History is
  bounded to 24 hours and requires at least five minutes of samples in the last
  hour and the same reset cycle. Insufficient data, unsupported Grok usage, zero
  burn, or an estimate after the window reset gives `n/a` where applicable.

### Picking an account without launching (`sb pick`)

`sb pick claude` prints the next eligible account, such as `claude/personal`.
`sb pick codex --min-headroom 20 --json` returns the selection and normalized
usage in JSON. The minimum is 0–100; unknown usage is eligible only at 0.
Selection follows routing eligibility and ranking, ignores all pins, and writes
no state. Exit codes are 0 for a pick, 2 for invalid input, and 3 if none is eligible.

`SB_ACCOUNT` is checked only when `sb` routes or launches (including
`classify` and dry runs). Commands such as `pick`, `status`, `doctor`, `jobs`
and `mcp check` work even if it names no account.

## Automatic cooldowns

When a CLI launched by `sb` hits a rate or usage limit, that account is put on
cooldown until it resets, and `sb` says so on stderr:

```
sb: claude/work hit its usage limit; cooldown until 15:00 AEDT (from claude output)
```

`sb` still exits with the CLI's own status. Nothing the CLI printed is stored.

**Headless or piped runs** (`sb exec`, MCP `sb_exec`, or any launch whose stdout
is not a terminal): output streams through as usual while the last 64 KiB of each
stream is checked in memory. The child writes to a pipe, so it may drop colours.
These messages are recognised, only on a failed run:

| Tool | Detected | Reset read from the message |
|---|---|---|
| `claude` | "You've hit your … limit · resets …", "… limit reached ∙ resets …", "Claude AI usage limit reached\|epoch", API 429, JSON/stream-json equivalents | yes |
| `codex` | `ERROR:` usage limit, out of credits, spend cap, quota exceeded, 429 retry limit, `--json` equivalents | "try again at/in …" |
| `agy` | `RESOURCE_EXHAUSTED` 429, "Individual quota reached", `AGY_ERROR` (also exit 0 after a print timeout) | "Resets in …" |
| `grok` | plan/team rate limit, free usage limit, weekly limit, API 429 | rarely printed |

If a failed run prints nothing recognisable, `sb` also checks the account's usage
(as below), because `claude -p` can fail on a limit without saying why.

**Interactive runs** (a terminal): `sb` does not touch the terminal or read the
session. After the CLI exits it reads that account's usage (the same zero-token
sources as `sb usage`) and cools it down only if a weekly or five-hour window is
**100%** used. This can take a few seconds, up to the usage timeouts.
- `claude` needs a live `/usage` directory (`config_dir`, or
  `~/.local/share/claude-usage/{work,personal}`) or a statusline snapshot.
- `agy` checks the primary (Gemini) windows only.
- `grok` checks its weekly allowance.
- A short-lived per-minute rate limit is not visible this way.

**Until when:** the reset the CLI printed; else the reset of the fully used usage
window; else the configured default. At most 720h, and an automatic cooldown never
shortens an existing one.

A limit on one model (for example an Opus or Fable weekly limit) cools down the
whole account, because `sb` does not choose models. Clear it if you want to keep
using another model.

```toml
[cooldown]
auto = true       # false: never set cooldowns automatically
default = "1h"    # used when no reset time is known
out_of_credits = "6h"  # same, for credit or spend-cap stops
```

```sh
sb status                                 # shows until when, and why
sb cooldown codex/work --duration 1h      # set one by hand
sb cooldown codex/work --clear            # remove it (--dry-run previews)
```

CLI wording changes between releases; an unrecognised message simply means no
automatic cooldown from output.

## Mid-task handoff

If the account running `sb exec` (or MCP `sb_exec`) hits a rate or usage limit,
`sb` sets the cooldown as above and continues the job on the next account:

```
sb: claude/work hit its usage limit; cooldown until 15:00 AEDT (from claude output)
sb: handoff 1/2 claude/work -> claude/personal (usage_limit, resets 15:00 AEDT)
```

It is the same genuine CLI in headless mode, with no proxy and no stored
credentials. The next account's prompt is a briefing:

- that this is a continuation: which account stopped, why, its reset if known,
  and the handoff number;
- your original task, verbatim;
- `git status --porcelain=v1` and `git diff --stat` of the current directory (if
  it is a git repository), with an instruction to inspect `git diff` first and
  not redo finished work;
- the last 40 lines of the previous run's stdout, without ANSI escapes.

**Which account is next**

1. Another account in the same family, ranked as usual.
2. Otherwise another family, in the usual fallback order.

Signed-out, cooled and already-used accounts are skipped. The routing rules still
hold: Antigravity is never reached from another family; in a shared
`quota_pool` only the first member is ever picked, and if it is exhausted no
other member replaces it; metered `grok` needs `allow_metered_fallback = true`
or to have been selected for the job.

**Codex accounts:** in [openai/codex#20884](https://github.com/openai/codex/issues/20884)
an OpenAI staff member wrote "You should not be using multiple accounts to
circumvent the rate limits of your subscription plan." So after a Codex limit,
`sb` does not hand the job to another Codex account (directly or later in the
chain); it moves to another family, such as Claude. `codex_account_hop = true`
allows it. Codex limits still set cooldowns either way.

The same setting covers **new** runs (`sb "<task>"`, `sb run`, `sb exec`, MCP
`sb_exec` and `sb_route`, `sb classify`, `sb codex`) and handoff targets. The
first configured Codex account is the **primary** (`codex/work` by default).
While it is cooling down, or at `usage_exhausted_pct` on a known window, no Codex
account is picked automatically: task routing and handoff move to another family,
or stop with no eligible account (`sb codex` exits `3`). A primary that is merely
signed out (or of unknown login) is not limited, so your other Codex accounts are
used as usual, as they are while the primary is fine. Pins (`--account`,
`SB_ACCOUNT`, TOML `pin`, `sb codex personal`) are unaffected. `--json`
candidates explain a held account in `skipped`. `codex_account_hop = true` lets
another account stand in for a limited primary.

**No handoff** for pinned runs (`--account`, `SB_ACCOUNT`, TOML `pin`; `sb` says
so), for interactive launches (`sb "<task>"`, `sb claude`, ...), when `sb` is
interrupted or the CLI is killed by a signal, or with `[cooldown] auto = false`.
`--dry-run` shows only the first pick.

**Exit status** is always that of the last CLI that ran, including when no
account is left or `max_handoffs` is reached (stderr says which). Exit `3` still
means nothing could be launched.

```toml
[handoff]
enabled = true
max_handoffs = 2          # per job; 0 disables
codex_account_hop = false
briefing_max_bytes = 8192 # 1024..65536
```

**Things to know**

- The briefing, including the previous output and changed file names, goes to
  the next account's provider, which may be a **different company**. Set
  `enabled = false` if that is not acceptable.
- `sb` never writes the briefing or output to disk. It is a command-line argument
  of the next CLI, so local process listings can see it, and that CLI may keep it
  in its own session history.
- Output from every run streams to the same stdout, one after another.
- `codex exec` prints its progress to stderr, so a briefing after a Codex limit
  may quote little output; the git state is the main record there.
- Piped stdin goes to the first run only.
- `briefing_max_bytes` never cuts your task. If the task alone is bigger, the git
  and output sections are left out.
- The decision log gets one record per handoff
  (`handoff from claude/work: usage_limit`).

The "hand off, don't restart" briefing follows
[mustikon/cli-relay](https://github.com/mustikon/cli-relay) (Apache-2.0).
[gabi200/crossagent](https://github.com/gabi200/crossagent) explores similar
rerouting ideas; no code was taken from either.

## Decision Log & Calibration

Task launches, explicit launches, dry-runs, and `sb classify` append a local
JSONL record to `$XDG_DATA_HOME/switchboard/decisions.jsonl` (mode `0600`,
rotates at `[log] max_bytes`). Pass `--no-log` or set `redact_task = true` to
omit task text while keeping `task_sha256`.

Label past decisions and check calibration locally:

```sh
sb feedback last --ok
sb feedback last --family claude
sb tune
```

## Agent guide

The agent guide lives in [skills/sb/SKILL.md](skills/sb/SKILL.md); `sb help --agent` prints it.

## Machine Output & Exit Codes

Every reporting command supports `--json` (one JSON document on stdout) and
`--plain` (stable tab-separated fields), honors `NO_COLOR` / `TERM=dumb`, and
never prompts (`--no-input` is accepted). Run `sb schema --json` for the full
command and JSON contract.

- `0` — success (including partial `usage` success)
- `1` — operational or all-source failure
- `2` — invalid arguments or config, or a `--model` the account does not support
- `3` — no eligible signed-in account, including none under `--stop-at`

## Development

```sh
make ci          # format check, vet, tests, and local build
make darwin      # cross-compile darwin/arm64
```

See [SPEC.md](SPEC.md) for the full technical contract and safety invariants.

## License

MIT — see [LICENSE](LICENSE).
