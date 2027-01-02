# switchboard v0.1 (`sb`)

## Purpose and boundaries
A local-first Go CLI that selects among your own coding CLI logins and launches the genuine tool with exec. No provider traffic proxy, token store, OAuth extraction/refresh implementation, or subscription API emulation. Pluggable provider adapters; honest support documentation.

## CLI contract
Use Kong, `cmd/sb` and `internal/`, colocated tests, gofumpt/goimports. Data to stdout, diagnostics to stderr. Human default, stable `--plain`, one-document `--json`, `--version`, `--no-input`, `--dry-run`, help and NO_COLOR. Validate before acting. Exit 0 success, 1 operation failure, 2 usage/config validation, 3 no eligible account (including none under `--stop-at`). `sb schema --json` describes the actual command tree and contracts. Linux and macOS, including darwin/arm64. `make ci` = pinned formatting check, vet, tests and build. No secrets in output, errors, schema, config, tests, subprocess diagnostics, or logs.

## Launcher behavior
Launchers default to `work` when no profile is given, consume `work`/`personal` if present, forward all remaining argv unchanged, resolve the real executable on PATH, then exec. Grok only: when PATH has no `grok`, an executable regular file `grok` or `grok.exe` is used, looked up in `$GROK_HOME/bin` (`GROK_HOME` is the grok folder itself), then `.grok/bin` under `HOME` (both from the account's mapped environment), then `.grok/bin` under the user's home; relative directories are ignored. Status, doctor, launches and usage share this lookup.
* `sb claude [work|personal] [-- args]`: work CLAUDE_OAUTH_TOKEN_1 or personal CLAUDE_OAUTH_TOKEN_2 maps to CLAUDE_CODE_OAUTH_TOKEN; ANTHROPIC_API_KEY must be absent. Missing token fails without printing it. Other env/argv preserved. On macOS ~/.zshrc exports these env vars from Keychain services claude-oauth-work / claude-oauth-personal; doctor may check presence but never output a value. No new direct secret extraction.
* `sb codex [work|personal] [-- args]`: CODEX_HOME is ~/.codex or ~/.codex-personal, mkdir -p if needed, then run codex as a child. Never inspect auth files. Note existing codex-as currently omits mkdir; this requested improvement is intentional. Explicit family commands balance within that family using status, cooldowns and usage, without a classifier or family fallback (Codex also follows the Codex primary rule). Only an explicit --account tool/profile flag (validated to match the family) or positional work/personal selector pins and bypasses status/usage/cooldown checks. SB_ACCOUNT and TOML pin apply only to task routing.
* `sb agy [<profile>] [-- args]` (Antigravity): every Antigravity account execs the genuine `agy` found on PATH. Accounts come from config `[[tool_accounts]]` entries (`id = "agy/<profile>"`, required safe `label`, optional `home`, optional `quota_pool`); with none configured there is one implicit `agy/personal` (label "Antigravity", no home, no pool). No Antigravity account is hard-coded beyond that default. An account without `home` leaves the process environment and HOME unchanged. An account with `home` mirrors the isolated-profile launcher: HOME = that directory (absolute, or `~/` relative to the process home), AGY_REAL_HOME = original HOME unless already set, XDG_CONFIG_HOME/XDG_DATA_HOME/XDG_CACHE_HOME/XDG_STATE_HOME under it (`.config`, `.local/share`, `.cache`, `.local/state`), umask 077 at exec. sb never creates, reads or copies profile/credential files. A positional configured profile or `--account agy/<profile>` pins exactly as for claude/codex; `sb agy` alone balances the auto-eligible accounts (see shared quota pools). Routed tasks launch `agy --prompt-interactive "<task>"`.
* Shared quota pools: accounts with the same non-empty `quota_pool` share one allowance. Automatic selection (unpinned `sb agy`, routed tasks) considers only the pool representative, the first configured member; other members are used only when pinned. A representative at or over `usage_exhausted_pct` on any known window is excluded rather than replaced by another member, so selection falls through to other accounts/families, or exits 3 for `sb agy` with no other auto-eligible account. Different pools and unpooled accounts are independent. Unknown usage keeps a representative eligible.
* Tests must inspect child argv/env using fake binaries/executor; only variable names or booleans in proof.

## Status and diagnostics
Default usage and status text uses aligned human tables; scripts use stable `--json` fields or `--plain` tab-separated labelled rows. Table spacing and wording may change. Usage columns are Tool, Account, Used this week, Used 5h, Status, Last read, Burn/h, Stop at, Domain and Note. Plain usage rows append `burn=` and `stop=` after `domain=`.
`sb status [--json|--plain]` (see Automatic cooldowns for its cooldown fields and Account health and family failover for `health`): the four Claude/Codex launch accounts plus every configured (or implicit) Antigravity account, login state from genuine `claude auth status --json` and `codex login status`, using each mapped environment. Antigravity status runs no subprocess: `agy` must be on PATH and login is the existence (stat only, never opened) of `<account HOME>/.gemini/antigravity-cli/antigravity-oauth-token`; a present marker can still be an expired sign-in. Bounded timeouts. Never run inference to discover login, and never relay raw command output/errors. Logged-in is NOT a remaining-credit claim.
`sb doctor`: binary PATH presence (claude, codex, agy; grok by the lookup above, for every Grok account), env/Keychain presence only, Codex dirs and Antigravity account HOME dirs, actionable fixes. No automatic installation, login, config writes, or secret printing.

## Automatic routing
`sb "<task>"` and `sb run "<task>"`, global flags accepted including `sb --dry-run "fix a flaky test"`. Rules from config select deterministically and print pick + reason. Skip signed-out and cooldown accounts. Without dry-run, launch chosen real tool with task as its prompt. `--dry-run` must neither launch a task nor write cooldown/usage-cache state or create homes; a local decision-log append is the intentional exception unless `--no-log`. Launch accounts: built-in claude/work, claude/personal, codex/work, codex/personal, plus Antigravity accounts from `[[tool_accounts]]` (default agy/personal); sample TOML. Flags > env > user config > built-in defaults; document supported overrides. Config: $XDG_CONFIG_HOME/switchboard/config.toml else ~/.config/switchboard/config.toml. State: $XDG_STATE_HOME/switchboard else ~/.local/state/switchboard. Restrictive atomic state writes. No credential values in state. Local cooldowns are set automatically after a launch hits a limit (see Automatic cooldowns) and can be reported or cleared by hand with `sb cooldown`. sb starts the genuine CLI as a child and waits for it. No proxy or background supervisor.

## Optional Classifier
Classifier interface, deterministic rules and optional Jev adapter. Config TOML
`[classifier]` fields: `provider`, `base_url`, `model`, `api_key_env`,
`api_key_file`, `api_key_keychain`. Provider defaults to `typesafe`; its defaults
are https://api.typesafe.ai, jev-1.14.0, TYPESAFE_API_KEY. Provider `ai-gateway`
defaults to https://ai-gateway.vercel.sh/typesafe, typesafe-ai/jev-1.14.0,
AI_GATEWAY_API_KEY. Provider `off` never resolves keys or calls Jev.
Unknown providers, invalid config and unknown TOML keys fail with exit 2.
Overrides `--classifier-provider` / SB_CLASSIFIER_PROVIDER,
`--classifier-base-url` / SB_CLASSIFIER_BASE_URL and `--classifier-model` /
SB_CLASSIFIER_MODEL follow flags > env > config > built-in defaults.

Resolve keys in order: configured env, optional key file (expand `~/`), then on
darwin only optional generic-password Keychain service using
`security find-generic-password -w -s <service>` with a one-second timeout.
Trim whitespace; missing, unreadable or empty sources fall through to the next
source, then rules. Never output keys or subprocess diagnostics. Doctor reports
provider and key presence only (env, readable file, or darwin Keychain lookup
without -w/-g); off needs no key. No automatic writes.

POST `{base_url}/v1/systemone` after trimming trailing slashes, with
Content-Type application/json, Bearer key, configured model and typed Choice/Score
questions/answers. Three-second bound. No key => no HTTP call. Errors, wrong
model, invalid response, ineligible choice or chosen family probability below account_floor
=> deterministic rules. Accept the configured response model or its equivalent
with/without the `typesafe-ai/` prefix. Never echo keys or raw responses.
No Decision fallbacks, providerOptions or OpenAI response emulation.

Choice criteria are contrastive family objects, merged per-field from built-ins
and `[accounts.codex]` / `[accounts.claude]`. Unknown family IDs are allowed but
have no effect until launchable; unknown fields and empty merged what fail.
Codex: implementation/tests/refactors/everyday coding; Claude: design,
architecture/writing/harder reasoning. AGY (Antigravity) is launchable for tasks that explicitly ask for Antigravity/Gemini; Grok is a non-launchable placeholder. Antigravity is reached only when it is the selected family (rule/default, Jev choice, or explicit pin), never as an automatic fallback from Claude/Codex.
Only unique tools from signed-in, not-cooldown launch accounts enter Choice.
Score uses three structured situation objects with examples, object legends,
0..2 score and a valid 0/1/2 probability distribution.

TOML account_floor and difficulty_floor are finite 0..1, defaulting independently
to 0.5. Explicit account_floor wins; otherwise explicitly set legacy confidence
maps to account_floor (including zero). Omitting both now gives 0.5 rather than
the previous implicit 0.8. Choice confidence never gates acceptance. Difficulty
confidence only gates reporting of difficulty, never account selection; missing
or below-floor confidence gives null difficulty. No difficulty routing rule.

`sb classify --json "<task>"` and routing dry-run share routing eligibility,
login and cooldown checks. Both send task text when provider is enabled and a
key is resolved, but never launch, create homes or write cooldown/usage-cache state; they may append the decision log. JSON includes
tool/profile/reason/source/why and nullable probability, confidence, difficulty,
difficulty_confidence. Rules have null family metrics. Valid raw normalized Jev
choice and metrics remain in a nested jev object even on probability fallback.
Plain output: pick, family, source, probability, confidence, reason, why (tabs), then candidate rows. Status, doctor and
usage never call Jev. Tests use fake transports only.
References: https://docs.typesafe.ai/concepts/how-to-build-with-system-one,
https://docs.typesafe.ai/primitives/choice,
https://docs.typesafe.ai/primitives/score,
https://docs.typesafe.ai/patterns/probability-routing and
https://docs.typesafe.ai/patterns/confidence-routing.

## Strictly read-only usage reporting (same v0.1)
`sb usage --json` prints ONE document (rows also carry `blocked_reason`, see Account health and family failover):
```
{"schema_version":1,"checked_at":"2026-11-11T21:34:00+11:00","accounts":[{"tool":"claude","profile":"work","account":null,"plan":"Example","login_ok":null,"weekly_used_pct":null,"weekly_resets_at":null,"five_hour_used_pct":null,"five_hour_resets_at":null,"extra":{},"source":null,"error":null,"checked_at":"2026-11-11T10:34:00Z"}]}
```
Document-level `checked_at` is RFC3339 in Australia/Sydney with the actual offset (embed time/tzdata for portability). Each account row's `checked_at` is RFC3339 UTC for when that row was read or fetched (cache rows use the cache read/observed time; error rows use the attempt time). Entry keys always present; nullable unknowns, NEVER estimates. Percent numeric 0..100, reset strings only if explicitly known with timezone, other buckets in `extra`. `tool` is an extensible string (consumers may append their own tools, e.g. grokbot); no closed tool enum for this JSON contract. `sb schema --json` describes the stable versioned shape; see docs/usage.md.
Rows, 5 + N_agy (6 with the implicit default): claude work; claude personal; codex work (~/.codex); codex personal (~/.codex-personal); one agy row per configured Antigravity account in config order (`account` = configured label; `extra.quota_pool` = pool id when set), else agy personal (account "Antigravity"); grok CLI. There is no plain/implicit Claude row. Antigravity rows are account-keyed so routing can use them; the primary windows come from the "Gemini Models" pool (else the first pool with 5h/weekly windows) and every other pool/window (Claude/GPT etc.) is under `extra.pools`. Antigravity uses the built-in print-mode slash command `agy --output-format json --print /usage` (slash expansion, not a model prompt; `--disable-slash-commands` exists to turn it off) under each account's environment, with a 20-second per-row timeout. used_pct = (1 - remaining_fraction) * 100 clamped 0..100; failures, timeouts or no groups leave nulls with a fixed error. Antigravity plans stay null. Built-in account plans are configured labels, not inferred quota values. Account identifier only if safely provided, otherwise null. One adapter per source and per-source timeout; all-source failure => nonzero, partial success => 0 with per-row errors. Return complete JSON even when every source fails.
HARD SAFETY: the Grok billing read (see Grok usage source) is the one permitted agent-protocol call to Grok. No prompt/inference calls, no `codex exec`, no free text sent to a model (the only permitted `claude -p` is the built-in slash command `claude -p /usage --output-format json`, handled locally by the CLI like agy's `--print /usage`; never any other text, never `--bare`), no sign-in changes, no account-status execution. Read-only official status/usage commands only after verifying local help/semantics; no direct access to credential/token file contents, no unofficial authenticated HTTP APIs. Do not automate trust/login dialogs. Safe existing local usage snapshots may be read as cached (timestamp/freshness disclosed); do not expose session transcripts, secrets or prompts. Missing safe source => explicit nulls/error, not guessed values or a risky fallback. Usage reporting cannot call task executor, routing, or classifier; fake-backed tests must prove this, and no tests call live providers.
Read `/home/user/.local/bin/account-status` SOURCE ONLY as a map; NEVER RUN it. Its Codex check sends a model prompt and MUST NOT be copied. It maps Claude work/personal quota to interactive /usage under ~/.local/share/claude-usage/{work,personal}; AGY native --output-format json --print /usage and /credits (only if these are actual built-in commands, not prompts); Grok interactive /usage (do not send if unsupported, ambiguous or requires mutation). Plain Claude is login-only. The interactive-/usage mapping for Claude is superseded by the Claude usage source below. Prefer explicit nulls over unsafe probing. Codex may use an officially supported read-only status/rate-limit operation or existing local rate_limits records only, never a new turn. No signed-in browser driving, credentials inspection or private API shortcuts.

### Grok usage source
Usage runs only `grok agent --no-leader stdio`, with the binary found as for launches, working directory `/`, `GROK_DISABLE_AUTOUPDATER=1` and the account's environment. It writes exactly two JSON-RPC requests: `initialize`, then the CLI's `x.ai/billing` extension (`_x.ai/billing` on the wire), the read behind Grok's own `/usage`. There is no session, prompt or model call, `--no-leader` never connects to or starts Grok's background service, and the CLI does its own sign-in handling; sb never reads Grok's files or calls xAI itself. `x.ai/billing` is an extension of the official CLI, not a documented contract, so a release can change it. Only `config.creditUsagePercent` (capped at 100) and `config.currentPeriod` type and end are read; everything else in the reply, and all notifications, are discarded. A weekly period fills `weekly_used_pct`/`weekly_resets_at`; other periods report `extra.period_used_pct`/`extra.period_resets_at` and leave the windows null. `extra.period` names the period. Successful reads are cached per account (`grok-usage-cache-<profile>.json`, 0600, normalized values only) for `claude_usage_cache_ttl`. A missing binary, a failed read (including signed out) and a reply without a percentage are fixed row errors with null quota. Timeout 15s. Unknown usage is not exhaustion, and metered Grok fallback stays opt-in (`allow_metered_fallback`).

### Claude usage source
For `claude/work`, `claude/personal` and every `claude/*` account with `config_dir`, usage runs exactly `claude -p /usage --output-format json` with the same environment mapping as the login read (`CLAUDE_CONFIG_DIR` set, token/API-key variables stripped), stderr discarded, bounded stdout and working directory `/` (print mode skips the trust prompt, so no project settings may load). A missing config directory is not created. `api.anthropic.com/api/oauth/usage` and other undocumented endpoints are not used. `sb statusline` with no resolvable named profile records nothing and exits 0. There is no `claude/plain`; other accounts without an isolated directory are login-only.

The reply's `result` text is parsed line by line: `Current week (all models)` (required) is weekly; the reset is read from the line's `resets` segment, which may follow others (`· day 5 of 7 · resets …`); `Current session` is five-hour; `Current week (Fable)` becomes `extra.fable_weekly_used_pct`/`extra.fable_weekly_resets_at`; other weekly models go in `extra.weekly_by_model`. Resets use the IANA zone on the line, reported in Australia/Sydney; a missing year means the first occurrence no more than one day past, and a time without a date means today, or tomorrow once passed. With no session line, `extra.five_hour_window="none"` and `extra.five_hour_note="no 5-hour limit (Ultra)"`, five-hour fields stay null, plain output shows `five_hour=none (Ultra)` and the human table shows `none (Ultra)` and routing applies no five-hour constraint; with a parsed session line the marker is `limited`. `is_error`, a model turn, invalid JSON or no weekly line is a fixed error; raw text is never output or stored.

Claude rows get 15 seconds in usage and routing (10 for `/usage`). On failure the row uses the statusline snapshot, else login-only status, with `error` naming the failure. Successful reads are cached per account in the state directory (atomic 0600, normalized values only) for `claude_usage_cache_ttl` (default "3m", nonnegative; zero disables). A cache hit spawns no process, is labelled in `source` and has `extra.cache_age_seconds`. Dry-run/classify never write it.

## Verification / delivery
Tests cover argv/env parity, defaults, failures, output modes, usage-only command allowlist/no task execution, full-row schema (6 + configured Antigravity accounts), timeout/partial/all-failure, cached-only provenance, no secret reflection, routing precedence/eligibility, cooldowns and fake Jev. Run make ci, build Linux, cross-compile `GOOS=darwin GOARCH=arm64 go build ./cmd/sb`. Live coordinator checks: launch-account status (report failures honestly), codex personal -- --version and -- login status; claude work -- --version; dry-run task pick+reason; sb usage --json validated via jq; exact-value and pattern secret scan of all captured outputs, never print matching secret. No inference in verification.

Later work only: sticky sessions, CC-Router-inspired quota controls. No proxy.

## Automatic cooldowns

When a launch hits a rate or usage limit, sb puts that account (only) on a local
cooldown. `[cooldown]` TOML: `auto` (bool, default true) and `default` (positive
duration up to 720h, default "1h") and `out_of_credits` (same range, default
"6h", used instead of `default` for a billing stop); unknown keys fail with exit 2. A cooldown
never changes a child's exit status. `--dry-run` never writes cooldown state.

Captured launches are headless runs (`sb exec`, MCP `sb_exec`) and any launch
whose stdout is not a terminal. Child stdout and stderr stream through unchanged
(through pipes), and the last 64 KiB of each is held in memory for detection
only: never written to disk, state or logs. Detection (`internal/limits`) is per
tool, anchored to the CLI's own message shapes in the last 40 non-empty lines,
and requires a non-zero exit, except agy's exit-0 `[agy] print timeout` case.
Sources for each pattern are recorded beside it in code. A failed captured run
with no recognized message (not one ended by a signal) gets the usage check
below, since a CLI may fail on a limit without printing it.

Terminal launches (stdout is a terminal) are never piped. After the child exits,
sb reads that one account's read-only usage and cools it down only if a known
primary window (weekly or five-hour) is 100% used. This applies to claude (needs
a live /usage config directory or statusline snapshot), codex and agy (primary
pool only). Grok terminal runs are checked the same way. A lone `--version`, `--help` or `-h` argument skips detection.

Until is the first of: (a) the future reset printed by the CLI; (b) the latest
future reset among the account's 100% windows (for a printed usage limit, windows
at or over `usage_exhausted_pct`), from a fresh usage-cache row that shows a 100%
window, else a read bounded by the usage per-row timeouts; (c) `default`. Capped
at now+720h. An automatic cooldown never shortens an existing one. One stderr line
reports a new cooldown, in Australia/Sydney time.

`cooldowns.json` keeps its format (account id to time). The 0600 sidecar
`cooldown-meta.json` holds per account only until, kind
(rate_limit/usage_limit/out_of_credits/manual), source (`<tool> output`, `live usage`,
`default`, `manual`) and set_by (auto/manual); an entry whose until differs from
the state is ignored. Writes are atomic under a lock file. `sb status` JSON adds
nullable cooldown_until (RFC3339 Australia/Sydney), cooldown_kind,
cooldown_source and cooldown_set_by; plain/human rows add a fifth column (`-`
when none). `sb cooldown <account> [--duration D]` records set_by=manual and
replaces any cooldown; `--clear` removes it (not combinable with --duration).

## Account health and family failover

`sb status` probes logins and then reads quota, concurrently, for accounts that
are signed in (the same read-only sources and caches as `sb usage`). Each row
adds `health` (ok, cooldown, out_of_credits, signed_out, unknown),
`health_reason` (rate_limit, usage_limit, manual, out_of_credits, cooldown or
null) and `health_until` (RFC3339 Australia/Sydney or null). Order: signed out;
an active local cooldown (out_of_credits when that is its kind); no quota
reading (unknown); a source block or a window at or over `usage_exhausted_pct`
(default 95; out_of_credits or cooldown, until the latest reset of such a window); otherwise ok. `ok` therefore means a
reading showed room, never merely a login. Plain rows end `health=<value>`.

Sources may report that an account cannot run although its windows have room.
Codex `account/rateLimits/read` does so through `rateLimitReachedType`,
`spendControlReached` and `ordinaryUsageAllowed`; purchased credits override the
included-usage ones. Usage rows carry this as `blocked_reason` (out_of_credits,
usage_limit, rate_limit or null), and selection treats a blocked account as
exhausted.

Billing messages (Codex out of credits, spend cap, quota exceeded, spend limit;
Claude "Credit balance is too low" and "out of usage credits/extra usage") are
kind out_of_credits. Unpinned `sb codex|claude|agy|grok` launches without a
terminal then retry the same argv on the next eligible account of the same
family when stdout is empty or holds only the CLI's plain-text limit message,
at most `max_handoffs` times. A run with other or JSON output is not repeated, a
terminal session is never restarted (the next launch skips the account), and a
pinned run (`--account` or positional profile) records the cooldown, says it is
pinned and keeps the child's exit status. Piped stdin goes to the first run
only.

## Status cache

`sb status` keeps what it probed (login results, normalized quota values and the
safe email domain) in `status-cache.json` (0600) in the state directory for
`status_cache_ttl` (default "2m"; "0s" disables). It is reused only while it is
younger than the TTL, lists the same accounts and no cached window has passed
its reset. `sb status --refresh` probes again and bypasses the Claude and
Grok usage caches. `sb login` discards the cache. Dry runs and timed-out probes never write
it. Cooldowns are never cached: health is recomputed from current state on every
call. JSON adds top-level `checked_at`, `cached`, `cache_age_seconds` and
`cache_ttl_seconds`; each row adds `weekly_used_pct`, `weekly_resets_at`,
`five_hour_used_pct`, `five_hour_resets_at`, `blocked_reason`, `remaining_pct`
(100 minus the higher window), `quota_checked_at` and `quota_age_seconds`, null
when unknown. The table adds Left and Age; plain rows end
`health=<value>`, `left=<pct|null>`, `cache_age=<n>s`. Launch selection does not
read this cache.

## Headless runs

`sb headless <claude|codex|agy|grok> [profile] --prompt-file FILE|- [--cwd DIR]
[--yes] [--model M]` is one unattended run with the same flags for every family.
It is a separate command because `sb run`/`sb exec` take a task as their only
positional and route across families, so `sb run codex` already means the task
"codex". `--cwd` defaults to the current directory. The prompt must be non-empty
UTF-8 of at most 1 MiB.

| Family | Command | Prompt |
| --- | --- | --- |
| claude | `claude -p [--dangerously-skip-permissions] [--model M]` | stdin |
| codex | `codex exec --cd DIR [--dangerously-bypass-approvals-and-sandbox --skip-git-repo-check] [-m M] -` | stdin |
| agy | `agy --disable-slash-commands [--dangerously-skip-permissions \| --mode plan] [--model M] --print PROMPT` | argument, at most 100 KiB |
| grok | `grok --cwd DIR [--always-approve] [-m M] --prompt-file FILE` | file (`--single=PROMPT` for stdin and handoffs) |

Bracketed bypass flags are passed only with `--yes`. Without it agy gets
`--mode plan` instead (print mode otherwise writes without asking; plan mode
denies writes and commands, `--sandbox` does not), replacing any `--mode` in
`default_args`, and the other tools keep their own approval policy and
settings. That is not a guaranteed read-only mode: settings and `default_args`
may still allow writes, and a refused action may exit 0. Codex without `--yes`
in a directory with no `.git` in it or above it is exit 2 before launch (and in
`--dry-run`), unless `default_args` skips codex's check.
The child also runs in DIR. Account `default_args` come first. Selection, pins
(`[profile]` or `--account`), failover within the family, `--stop-at`, `--tag`,
model validation, decision log (with no task text) and exit codes match the
family commands. An argument prompt is visible in the local process list.
`--dry-run` prints `account<TAB>cd DIR && command` (prompt text replaced by
`<prompt>`) or, with `--json`, `dry_run`, `tool`, `profile`, `reason`, `cwd`,
`command`, `prompt_via`, `prompt_file`, `approvals_bypassed` and `id`.

## ACP harnesses (outbound ACP client, v1)

`[[acp_harnesses]]` entries (`name`, `command`, optional `timeout`; unknown keys
rejected) declare ACP agents that `sb headless <name> --prompt-file FILE|-
[--cwd DIR] [--yes]` runs as an ACP client (`internal/acpclient`, separate from
`sb acp`). `name` matches `[a-z][a-z0-9_-]{0,63}`, is unique and is not a
built-in tool or an `sb` command. `command` is a non-empty argv of at
most 64 entries of at most 4096 bytes, without NUL, executed without a shell;
its program is a PATH name, absolute or `~/`. `timeout` defaults to 30m, at most
24h. sb holds no harness credentials.

The harness is selected only by name. It is never routed to, a fallback, part of
`allow_metered_fallback`, or a handoff source or target. Its quota is unknown,
so `--stop-at` refuses it (exit 3, also in dry runs). A profile, `--account`,
`--model` and `--tag` are exit 2.

Flow: `initialize` (protocol version 1; fs read/write and terminal false),
`session/new` (`cwd`, empty `mcpServers`), `session/prompt` (one text block).
`agent_message_chunk` text goes to stdout, with a final newline added if absent;
other updates are dropped, harness stderr goes to stderr, and non-JSON stdout
lines are ignored with one note. `session/request_permission` is answered
`cancelled` unless `--yes`, which selects `allow_once`, else `allow_always`.
Other agent requests get -32601. sb cannot restrict a harness that acts without
asking.

Exit 0 on `end_turn`; 1 on any other stop reason, a launch, protocol or
authentication failure or a timeout; 128+n on SIGINT, SIGQUIT, SIGTERM or
SIGHUP. Setup is bounded to 60s, the run to `timeout`, each incoming line to
8 MiB and shutdown steps to 2s. The harness runs in its own process group:
`session/cancel` if a prompt is in flight, stdin closed, then SIGTERM and SIGKILL
to the group.

The harness environment is sb's without the webhook URL and signing key,
`SB_ACTIVE_ACCOUNT`, `CLAUDE_OAUTH_TOKEN_1`, `CLAUDE_OAUTH_TOKEN_2` and
configured `token_env` names. `--dry-run` launches nothing; `--json` has the
headless dry-run keys with `profile` empty and `prompt_via` `acp`. Runs are
recorded in jobs and webhooks as headless runs and in the decision log with
`family` the harness name, empty `account`, no label and no task text.
`sb doctor` checks each command is found. Harnesses are not in status, usage,
pick, models, login, cooldown, council, critic, MCP tools or `sb acp`.
See docs/harnesses.md.

## Guardrails and model discovery

`--stop-at P`, `--tag NAME` and `--no-model-check` are sb flags for the launch
commands (claude, codex, agy, grok, run, exec, headless, council, critic) and, like all sb flags, go before
a family name. `--stop-at` or `--tag` elsewhere, or an invalid value, is exit 2
before anything happens.

**--stop-at P** (0 < P <= 100, `%` optional). The binding quota is the higher of
the known weekly and five-hour windows; a blocked account counts as 100. For
this invocation P replaces `usage_exhausted_pct` in selection, failover and
handoff, so it can be lower or higher. Accounts at or above P are skipped and
named on stderr. A pinned account at or above P is refused and never replaced.
Unknown usage (neither the weekly nor the five-hour window known, and not
blocked) is treated the same way: skipped when unpinned, refused when pinned,
and named as `usage unknown` on stderr. One known window is enough, and it is
the binding one. No account left is exit 3. This applies to every launch command
above, including dry runs, failover, handoff and each council member and critic
role. There is no exemption by provider or account type, so an account whose
usage sb cannot read never launches under `--stop-at`. Routed runs read
Antigravity and Grok usage once selection reaches that family. The offline
`council` and `critic` dry runs use only cached readings (the usage cache or a
fresh status cache) and say so on stderr; without one they refuse although a
real run may launch. The check happens before a run starts; a running job is not
interrupted, and `critic` does not recheck between rounds. A cached reading
counts as known: from `usage_cache_ttl`, up to 5 minutes past it when a read
fails, from the Claude and Grok caches, or from a Claude statusline snapshot of
any age. MCP, ACP and `rex` do not accept the flag. Without `--stop-at`, unknown
usage stays eligible as described elsewhere.

**Request IDs and `--stop-at`.** `sb exec --client-request-id` does not replay a
refusal made before any launch when at least one account was excluded only for
unknown usage (a pinned account with unknown usage, or an unpinned run with
nothing eligible, even if other accounts were over P). The record keeps the
request fingerprint in state `unlaunched`, so a different request with that ID
still exits 2. It also keeps the refused cap (`stop_at`; `--stop-at` is not part
of the fingerprint). The same request runs again under the lock, and reads usage
again, only with `--stop-at` at that value or lower; a missing or higher cap is
exit 2, with nothing launched and the record unchanged. A lower cap that is
refused the same way replaces the stored one. MCP `sb_exec` cannot pass a cap,
so it cannot retry such a record. An unlaunched record with no stored cap
(written before the cap was kept) is exit 2: use a new ID. Every other outcome is
kept and replayed: refusals for limits, cooldown or sign-in (including an unread
account withheld by the Codex primary rule), anything that launched (including a
child exiting 3 and a handoff that then finds only unknown usage), and
unfinished records.

**--tag NAME** (`[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}`). Every account run (each
failover or handoff separately) reads that account's usage live before and after
and appends to `tags.jsonl` in the state directory (0600, rotated once at 5 MiB):
schema_version, tag, account, start, end, duration_ms, exit_code, before, after
(the four window fields, or null). No task text, argv or output. Informational
calls and dry runs record nothing.

`sb usage --by-tag` reads only those files. A run's delta counts when both
readings exist, the window's reset is unchanged (within 10 minutes) and usage did
not fall; otherwise it is unmeasured, not zero. Deltas are account-wide over the
run, so concurrent work on the account is included, and sources reporting whole
percentages show small runs as 0.

**sb usage --watch** repeats the report every `--interval` (default 1m, at least
1s; reads never overlap), `--count N` bounds it, and `--json` emits one document
per line. `--alert-at P` (also valid without --watch) prints
`sb: alert: <account> <window> N% used (threshold P%)` on stderr once per
crossing. SIGINT, SIGTERM and SIGHUP exit 0.

**sb models <tool> [profile]** (profile defaults to the tool's first account).
Source `config` is `[[tool_accounts]] models`, which replaces discovery. Else
`live`: Codex app-server `model/list` (hidden included), Grok `agent stdio`
`initialize`, `agy models`. Claude Code has no listing command, so Claude is
`static`, a list maintained in sb that may be incomplete. JSON: account, source,
source_detail, authoritative, models [{id, label (omitted if none), default,
hidden}], error. An unreadable live list is exit 1.

A launch naming a model (`--model`, `-m` for codex and grok, Codex `-c model=`,
including default_args; arguments after `--` ignored) is refused with exit 2 only
when an authoritative list (live and complete, or config) lacks it. Static or
incomplete lists and failed reads warn and pass it through. Live lists are cached
for an hour and re-read before any refusal. No check for Codex `--oss`,
`--local-provider`, `--profile` or `-c model_provider=`.

## Mid-task handoff

Applies only to `sb exec` (hence MCP `sb_exec`). A run that ends on a limit as
defined above (recognized output, or a failed run with a fully used window) gets
its automatic cooldown and the job continues on another account by launching that
tool's headless argv with a briefing as the prompt. `[handoff]` TOML: `enabled`
(default true), `max_handoffs` (>= 0, default 2, 0 disables), `codex_account_hop`
(default false), `briefing_max_bytes` (1024..65536, default 8192); unknown keys
and invalid values fail with exit 2.

No handoff when: pinned by `--account`, SB_ACCOUNT or TOML pin (stderr says it is
disabled for pinned runs); disabled; `[cooldown] auto = false`; the child was
ended by a signal; or sb received SIGINT, SIGTERM, SIGHUP or SIGQUIT.

Next account: first the failed account's family, then the other families in
`config.Fallback` order, each ranked as in routing. Only signed-in, auto-eligible,
not-cooled accounts that this job has not used. Never into agy from another
family. Grok only with allow_metered_fallback or when selected for the job.
Shared quota pool rules are unchanged. After any Codex account in the job hits a
limit, no other Codex account is used unless `codex_account_hop`
(https://github.com/openai/codex/issues/20884). The same setting applies the
Codex primary rule (under Family and account selection) to handoff targets: a job
with no Codex limit of its own does not hand off to any Codex account while the
primary is limited; it moves to the next family, or stops with the usual no
eligible account message naming the rule.

Briefing: plain text with the handoff number, previous account id, limit kind and
known reset; the original task verbatim; in a git work tree, bounded
`git status --porcelain=v1` and `git diff --stat` (3s each, no optional locks,
fsmonitor, external diff or textconv; omitted on any failure) and an instruction
to inspect `git diff` and not redo finished work; and at most the last 40
non-empty lines of the previous run's stdout, ANSI and control characters removed.
Quoted lines are prefixed `> ` so an echoed prompt is not detected as a new limit.
At most briefing_max_bytes, except that the header and task are never cut. It is
never written to disk, state or the decision log. Continuations get no stdin.

Each handoff prints `sb: handoff N/MAX from -> to (kind[, resets TIME])` on
stderr and appends its own decision (source rules, null metrics, no label, reason
`handoff from <account>: <kind>`; when none is eligible, empty family/account and
`; no eligible account`). Task fields are the original task, subject to
redact_task. `sb feedback last` therefore targets the latest handoff record.

Exit status is the last child's, also when no account is left or max_handoffs is
reached (including agy's exit-0 timeout); stderr says why it stopped. A handoff
target that cannot be started exits 1. `--dry-run` shows the first pick, notes on
stderr that handoffs happen only at run time, and writes nothing beyond the usual
decision log. MCP `sb_exec` adds a final content item: JSON `account` (ran last),
`limit` (only if that run hit one) and `handoffs` [{from,to,kind}].

## Family and account selection update
Rules/defaults prefer families, ignoring legacy profile suffixes. Bare claude/codex/agy
are also accepted; cooldowns and pins require full tool/profile. Preferred family
first, remaining families Claude then Codex. Jev returns a family and account_floor
is its probability floor; difficulty confidence never blocks a passing family.

Codex primary (new runs and handoff targets): the first configured Codex account is the primary.
Unless `[handoff] codex_account_hop` is true (default false;
https://github.com/openai/codex/issues/20884), automatic selection (task
routing, classify, dry-run, exec, explicit `sb codex`, handoff targets) uses no
Codex account while the primary is in cooldown or has a known window >=
usage_exhausted_pct, including when the primary is the only Codex account. Another account never replaces it: routing falls through to the next
family in the usual order, or exits 3 (a handoff keeps the last child's status).
A signed-out or unknown-login primary, or one with unknown usage, is not limited.
While it is not limited, all Codex accounts rank as below. Pins are unaffected.

Within each family use status-probe login (never usage login) and local cooldowns.
Exclude unknown/signed-out login and cooldown. Binding used is max(known weekly,
five-hour); headroom is 100 minus binding used. The binding window has higher
usage; equal usage binds to the sooner known reset. Any known window >=
usage_exhausted_pct (default 95, finite 0..100) sets the exhausted flag; ignore
extra windows. Rank under-cap accounts with headroom > 0, unknown usage (both
windows null). Exhausted accounts are excluded from automatic selection.

Within the under-cap tier, harvest eligibility requires headroom >=
harvest_min_headroom_pct (default 10, finite 0..100) and the binding window's own
reset known, in the future and within harvest_window_hours (default 6, finite
and >= 0; zero disables harvesting). Prefer the soonest binding reset among
harvest-eligible accounts; otherwise most headroom. Under-cap accounts below the
minimum still rank above unknown usage. Ties prefer work before personal. Harvest reasons use
"expiring soon: resets HH:MM ZONE, N% left"; most-headroom reasons use
"most headroom: N% left". Routing falls back to another family when no account in the selected family is eligible (signed out, unknown login, cooled or exhausted are not eligible), apart from the quota pool and Codex primary rules.
(handoff adds the Codex rule under Mid-task handoff). No usable account exits 3.

--account / SB_ACCOUNT / TOML pin are hard pins in that precedence: bypass Jev
and usage selection, fail exit 3 if unavailable. Explicit family commands only
honor the CLI flag or positional profile as pins, as described above.
Normalized quota cache: usage-cache.json beside cooldown state, atomic 0600 with
0700 parent, no secrets/raw blobs/task text. usage_cache_ttl defaults to "60s",
nonnegative duration. Fresh covered rows skip collectors. Fetch missing/expired
eligible rows at two seconds per row, or five under `--stop-at` (the `sb usage`
limit; longer source limits below are unchanged, and selection has no overall
deadline); errors/timeouts reuse cache up to TTL+5m, otherwise null usage.
Under `--stop-at` a fresh entry with neither window nor a blocked reason (such
as a login-only fallback) is read again, not reused.
Cache writes best effort on launch only. Dry-run/classify
never write cooldown/usage-cache state or create homes; decision logging is the only
intentional write unless `--no-log`. Task text still goes to configured keyed classifiers.
Usage stays isolated with 5 + N_agy rows and five seconds per row. Claude rows use 15 seconds and Antigravity rows 20 seconds in both usage and selection, and selection fetches them only when Antigravity is the selected family and only for auto-eligible accounts (pool representatives and unpooled accounts). Ties prefer config order.

Classify/dry-run include family/source/probability/confidence, final tool/profile,
account reason, why and existing difficulty/raw Jev metrics. candidates includes
account ID, status login, cooldown, numeric windows/resets, exhausted, headroom,
chosen, for pooled accounts quota_pool, and skipped when a rule excludes an account (pool member, pool exhausted, held for a limited Codex primary, or exhausted Codex primary). Reset reasons use Australia/Sydney named zones. Rules metrics null;
valid losing Jev numbers retained. docs/usage.md documents source limitations.


## Local decisions, feedback and tuning

All launches, including explicit family commands with passthrough argv, plus
classify and dry-runs, append normalized v1 JSONL
at $XDG_DATA_HOME/switchboard/decisions.jsonl (default
~/.local/share/switchboard/decisions.jsonl). Directory 0700, live file 0600.
[log] defaults: enabled=true, max_bytes=5242880, redact_task=false. max_bytes must
be a positive integer; unknown fields/invalid values fail Load, exit 2. --no-log
suppresses decision logging. No SB_NO_LOG override. Status, doctor, usage, schema
and cooldown never append decisions.

Before an append exceeds max_bytes, rename live to decisions.jsonl.1, replacing
the previous generation, then create live 0600. Both files remain 0600. Records
are indivisible, so one oversized line may exceed the limit. No compression.
Concurrent rotation is not coordinated between processes. Append failures use a
fixed stderr diagnostic and never change routing exit status.

Decision fields: schema_version=1, type=decision, unique RFC4122 UUID id, ts in
Australia/Sydney RFC3339 numeric offset (embedded tzdata), dry_run, explicit_family, task,
task_sha256, family, source (jev/rules), probability, confidence, difficulty,
difficulty_confidence, account, reason, override, exit_code, duration_ms.
Metrics are nullable as in classify. SHA-256 is lowercase hex of raw task bytes,
always present; redaction makes task null. override is null or {account,pin:true}.
explicit_family is always present: true for sb claude/codex/agy, false for run/classify;
old records unmarshal as false. Explicit family launches use source="rules".
No argv, keys, environment, tokens, raw HTTP/Keychain, candidates or usage rows.
Explicit launches have an empty task (null when redacted) and hash empty task bytes.
Handoff records are described under Mid-task handoff.
Failed selection attempts have empty family/account and no implicit label.
Successful dry-run/classify JSON includes id only when the log append succeeded.

Real launches run the CLI as a child and are logged after it exits, with its
exit_code and duration_ms (a launch failure records exit 1). Dry-run/classify use
null for both. CLI output is never logged. Logging is the only dry-run
write exception: no homes, cooldown or usage-cache writes.

sb feedback <id|last> requires --ok or --family/--account correction. last is the
most recent decision across retained generations, ignoring feedback. Family is
claude/codex/agy; account is a valid full launch account and also supplies its family.
Corrections must agree; --ok plus conflicting corrections fails exit 2. Missing
or unknown IDs, empty logs and absent labels fail exit 2 with fixed diagnostics.
Feedback appends even with --no-log or [log] enabled=false if the target exists.
Records include schema_version=1, type=feedback, own id/ts, decision_id, labelled
family/account and ok boolean. Same rotation/permissions. Explicit --account,
SB_ACCOUNT and TOML pin decisions contain an equivalent implicit label object
for that exact family/account on task routing; explicit family launches label only
CLI --account or positional profile (work/personal; agy: a configured profile) pins. Unpinned picks do not imply labels.

sb tune reads only live and .1 local JSONL, never providers, classifier or usage.
Missing files produce zeros/no recommendation. Join labels by decision id;
latest feedback replaces previous or implicit labels. A family label defines a
labelled decision. Count all retained decisions and labelled decisions. Report
per predicted family correct/n and accuracy (null when n=0).
For labelled Jev decisions with probability, floors .5/.6/.7/.8/.9 report
coverage=n_at_or_above_floor/n_labelled_jev_with_probability and
accuracy=n_correct_at_or_above_floor/n_at_or_above_floor (null when n=0).
Recommend highest accuracy among floors with >=.80 coverage, ties higher floor.
No qualifying floor means no recommendation. Fewer than 30 family labels sets
too_few_labels=true and an explicit provisional warning. Compute tables anyway;
no automatic configuration changes. Implicit pins may inflate measured accuracy.
Stable tab-separated human/plain output and one JSON document; schema --json
includes these commands and contracts. Labels whose decisions rotated out do not
contribute. Tests use temporary homes/data directories and fakes only.

## sb rex (Rex launch helper)

`sb rex run|reap|ls|close|fold` keeps one Rex session per repo slug and one named
window per job (see docs/rex.md for syntax and settings). Settings: env
(`SB_REX_SERVER`/`SB_REX_STATE`/`SB_REX_LOG_ROOT`) > optional `[rex]` config table
(`server`, `state`, `log_root`; paths absolute or `~/`, unknown keys rejected) >
default (state, log root only). `SB_REX_BIN` is env-only. There is no default
server: without one, run/reap/close/fold exit 2 before any side effect (naming
`SB_REX_SERVER` and `[rex] server`), `--dry-run` reports server `<unset>`, and
`ls` prints state only with a stderr note. Read-only calls (ls, window ls,
block ls, wait --for) retry 3x at 300ms; mutating calls never retry. Rex is
invoked as `rex --autostart=false -S <server> ...`; IDs (not labels) are stored in a
version-1 JSON state file written atomically under a flock. `run` tees output to
`<log root>/<repo>/<job>.log` inside `bash -lc` with pipefail, so the window exit
status is the command's. Exit codes: 0 ok, 1 failure/ambiguous session labels,
2 invalid input or job already running. Each `run` appends a decision-log record
`type=rex_job`, `family=rex` with repo, job, session_id, window_id, exit_code,
duration_ms and argv_sha256 only (never command text); readers, tune and feedback
ignore it. Tests use a fake rex binary only.

## Local MCP connector

`sb mcp` validates config before serving newline-delimited JSON-RPC on stdio.
All tools declare the four MCP hints. Read-only tools are `sb_route` (dry-run
with `--no-log`), `sb_status`, `sb_usage` and `sb_jobs`. Writes are `sb_council`, `sb_exec` and
`sb_cooldown`. Only cooldown is local-only. `sb mcp check [--json]` validates
config and runs initialize and tools/list in memory without launching CLIs or
writing state. Exit 0 on success, 1 on failure, 2 for invalid input or config.

## ACP agent (sb acp)

`sb acp` serves newline-delimited JSON-RPC 2.0 over stdio as an ACP agent.
It accepts `initialize` (protocol version 1), `session/new` (an existing absolute
`cwd`; `mcpServers` ignored), `session/prompt` (text blocks), and the
`session/cancel` notification. Initialization is not required before other
methods. Each session permits one prompt at a time. Each prompt is a fresh
routed headless execution; bounded in-memory prior turns are replayed as text,
not resumed as a CLI session. Routing, pins, cooldowns and handoff apply.

Child stdout is wrapped in `session/update` notifications with `sessionId` and
`update: {sessionUpdate: "agent_message_chunk", content: {type: "text", text}}`.
Only JSON-RPC messages appear on stdout; diagnostics and child stderr go to
stderr. Prompt responses use `stopReason: "end_turn"`, or `"cancelled"` when
cancelled. Cancellation kills the child process group and drops the cancelled turn
from replay. Failed turns retain the user prompt without the failed reply. EOF
cancels all running prompts and exits 0 after cleanup. SIGINT, SIGTERM and SIGHUP
cancel all process groups and exit with 128 plus the signal number. Lines over
32 MiB are discarded and receive -32600 "request too large" with null id;
subsequent requests are served. Failed routed runs return JSON-RPC error -32603 with a safe sb reason;
the [ACP errors page](https://agentclientprotocol.com/protocol/v1/error) defines this
as an unexpected receiver failure. Child failures name the final account and exit
code, with a fixed Codex trusted-directory hint only when the final child stderr
contains a known refusal, or otherwise a pointer to sb's stderr log. Parse errors use -32700, unknown requests -32601, invalid
parameters or a busy session -32602 ("session busy: a prompt is already running"), unknown sessions -32002 ("session not found", with the requested `sessionId` in error data), and session ID generation failure -32603.
Unknown notifications are ignored. `--dry-run` is rejected with exit 2.

The spike has no tool calls, diffs, plans, permission requests, client filesystem
or terminal capabilities, session/load, authentication, modes, or MCP server
passthrough. CLI output may arrive late or in one chunk.

## Read-only account pick

`sb pick <claude|codex|agy|grok> [--min-headroom N] [--json]` uses routing
selection without pins or writes. N is 0..100; unknown usage is eligible only
at zero. Plain output is the account ID; JSON includes family, account, reason,
headroom_pct, weekly_used_pct and five_hour_used_pct. No eligible account exits 3.

Account `default_args` contains at most 16 nonempty strings of at most 256
bytes, without NUL or newlines. Defaults precede launch arguments; user flags
with the same name override them, and Codex `-c`/`--config` match by key before
`=`. Informational calls and status, usage and login probes omit defaults.

Usage keeps up to 24 hours and 288 normalized samples per account, spaced at
least one minute apart. Binding-window burn uses samples in the current cycle
within the last hour, at least five minutes apart. The stop estimate is null
when it would fall after reset; JSON exposes burn_pct_per_hour, burn_window and
reaches_stop_at, and the table and plain output show burn and stop as described above. Insufficient history, unsupported Grok
usage, nonpositive burn, or an estimate after reset yields `n/a` where applicable.
Pick ignores all pins, writes no state and exits 2 for invalid input or 3 when no
account is eligible.

## sb cloud (Claude Code cloud jobs)

`sb cloud claude|send|session|close|poll|clean|setup` (syntax and user guide: docs/cloud.md).

- `claude` picks a Claude account as other launches do (balanced, `[profile]` or
  `--account`; `--stop-at` applies, `--tag` does not), requires exactly one of
  `--prompt`/`--prompt-file` and a git repository whose GitHub `owner/name` comes
  from `--repo` or the origin remote (which must agree). It sends the job into a
  free pooled session (below) or creates one with `claude --name
  'sb: <owner/name> <slot>' --cloud
  <prompt + [sb-cloud-job:<token> turn:1]>` in a pseudo-terminal, without
  `default_args` or sb's webhook variables, waits at most 90s for the session
  report, then tears the process group down. The folder-trust dialog is answered
  only with `--trust`, at the canonical repository root; without `--trust` it
  exits 1. No key is sent until 500ms after the dialog appears, as claude may
  reset the cursor while starting. The trusting choice is the exact wording
  `Yes, I trust this folder`, optionally numbered; a wider label never counts.
  Enter is pressed with the cursor on it, or, when the cursor starts on `No` and
  both choices are listed, after an arrow key towards it and a redraw (250ms
  settle) that shows the cursor on that exact wording. A cursor-only redraw (no
  option text on the cursor's line) counts only when the dialog listed exactly
  two choices, the trusting one and a `No,` one. A redraw still on `No` is
  retried 500ms later, three arrows at most; any other redraw gets no Enter. No
  other prompt gets input.
- Pool: up to `cloud.pool_size` (default 3, 1..50) sessions per repository and
  account, in `sessions` in the state file, each with a slot, a role (that of its
  first job) and last use. A job goes, with the `send` command line, into a free
  session of its `--role` (default `build`), last used first; else a new one takes
  the lowest empty slot if the pool (all roles) has room. With the pool full and
  no session of the role (one being created counts as the role it is for), the
  longest-unused free session of a role holding more than one slot is replaced,
  as `--new-session` replaces: printed with its URL, kept if creation fails, and
  shown by `--dry-run`. While such a role has a busy or starting session the
  refusal is waitable; with one slot per other role it exits 4. Free means: no open job
  in it, and the latest `Stop` of its last job reported head on an origin branch
  and no uncommitted files, stashes, unpushed local branches or unsafe worktrees.
  A session with no report (older hook) is `unknown`, reused only with
  `--reuse-unknown`; one with unpushed work is never reused. `--new-session`
  creates within the same limits; with the pool full it replaces a free or
  unknown session (own role first, free first, longest unused), kept if creation
  fails, and is refused if there is none.
- Limits: `cloud.account_limit` (default 15, 1..200) open jobs per account. A job
  is open while its latest sent turn, or a turn of unknown delivery, has no reply
  and it is not closed. One with no hook record for `cloud.quiet_after` (default
  2h, 1m..720h) is `quiet`: it no longer counts against the account, but still
  holds its session. No room exits 4 with nothing sent. `--wait-slot D` (at most
  24h) polls and retries, holding no lock, while a finishing job could make room.
- A slot is reserved, and the job recorded, under the state lock before `claude`
  runs; `launch` is `reserved`, then `sending`. The launcher holds a per-job file
  lock. When it is free while `launch` is set, the process is gone: a `reserved`
  job is removed, a `sending` one kept with delivery unknown, and the slot being
  created is released. Before reserving, `claude` polls the repositories of the
  account's and repository's open jobs once (best effort).
- `--ticket KEY`: at most one open job per repository, ticket (case-insensitive)
  and role, across accounts, checked under the same lock; else exit 5 naming the
  job and session. `--take-over REASON` closes the holder, records the reason on
  both jobs and warns that its session may still run and push.
- `close <id> [--reason]` sets `closed_at` on an open job (state unchanged) and
  retires its session from the pool; it cannot stop the cloud session and says so.
- Fallback: when `claude` exits non-zero or reports `ok:false` for a pooled
  session, one new session is created in its slot. Unknown delivery (timeout,
  interrupt, signal death or exit 128 and above, exit 0 without a report, or
  non-zero with `ok:true`) never creates a second session: exit 1, and the job is
  kept `running`, `turn` 0, so a late reply matches and its ticket stays held. A
  creation that times out, or exits 0 or by signal without a report, is unknown
  too; one that exits 1..127 without a report, or stops at the trust prompt,
  keeps no job.
- Job output adds `role`, `ticket`, `closed_at`, `quiet` and `started`: true once
  any hook record arrived, false when the session's (or, for a new one, the
  repository's newest) hook reports prompts and none has, else absent. There is no
  waiting-for-input state: no documented hook event gives it reliably.
- `session` lists `repo`, `account`, `slot`, `role`, `session_id`, `session_url`,
  `title`, `jobs_sent`, `created_at`, `last_used`, `state`
  (`starting|busy|free|unpushed|unknown`), `job_id`, `ticket`, `work`, `quiet` and
  `idle` (all jobs finished, no use or record for `quiet_after`), filtered by
  `--repo`/`--cwd`/`--account`/`--slot`. `--reset` forgets those of one repository,
  keeping jobs and never archiving or deleting the cloud session, and says so.
- A Claude session id names a job only while one job has it; `send` and `poll
  --job` reject a shared one (exit 2).
- `send` runs `claude -p <prompt> --cloud <session> --output-format json` on the
  job's account (or `--account`), at most 60s. Turn numbers are never reused. It
  is refused for a closed job, beside another open job in the session (exit 4),
  and when reopening a finished job would pass the account limit (4) or its
  ticket (5).
- `poll` reads only `refs/heads/replies`, with `If-None-Match`, over REST with
  `GH_TOKEN`/`GITHUB_TOKEN` or else `gh api`. 404 means no replies yet. Lines
  match by job token and turn, or, unlabelled, by a hook or cloud session id that
  only one job can own (jobs sharing a cloud session are never guessed between).
  `UserPromptSubmit` lines mark a turn as arrived and are not replies. A `Stop`
  line's `work` (`branch`, `head`, `pushed`, `uncommitted`, `stashes`,
  `unpushed_branches`, `unsafe_worktrees`) is kept on the job. Records
  stamped over 5 minutes ahead are ignored. A job is `ok` when its latest sent
  turn has a `Stop` reply, else `running`; the highest answered turn is stored,
  so the capped reply list cannot undo it. Reply files over 5 MiB (by tree size)
  are skipped, reported in the poll result and noted on a job whose session
  names the file. `--watch` is bounded by `--timeout` and backs off to
  `--max-backoff`. A poll cut short (timeout or interrupt) before one whole round
  exits 1 and marks unread repositories `incomplete`. No `--dry-run`.
- `clean` prunes `replies`. A file is touched only if every line in it belongs to
  local jobs of the repository. Every line of an unfinished job (latest turn
  unanswered, or a send pending with unknown outcome) stays. A finished job's lines
  can go only if all are stored locally, except its latest `Stop` reply (both the
  newest and the latest turn's, if those differ), whatever other jobs in the file
  have. Finished jobs' `UserPromptSubmit` lines and an unlabelled `SessionStart`
  of a shared session can go. Kept lines are
  unchanged and newline-terminated, so the hook can append. A file with no lines
  left is deleted; one with nothing to drop, and all other files, are kept, and the
  branch is never emptied. It makes one commit on the current tip through the Git data API and
  updates the ref with `force: false`, replanning on rejection (three attempts).
  It touches no other ref and no local state: the next poll reads the changed
  blobs and finds no new reply. `--dry-run` only reads. Output (`repo`, `status`,
  `dry_run`, `removed` for deleted files, `rewritten`, `kept`, `commit`, `note`)
  gives a reason per file. Cloud sessions are never archived or deleted: there is
  no documented CLI way, so it is done by hand in the Claude app.
- `setup` installs and pushes the reply hook (current branch, or a temporary
  worktree for `--branch`/`--pr`) and optionally creates a push webhook whose
  secret is read from the environment and sent only in the request body. The
  hook does nothing outside cloud sessions and reports no reply text for
  sessions without a job marker. On `UserPromptSubmit` with a marker it records
  the arrival, and on `Stop` the checkout state (no file names or content). It caches the marker in a 0700 per-user
  directory (under `XDG_RUNTIME_DIR`, else `HOME`, else `/tmp` with the uid) and
  does nothing if that path is a symlink, foreign-owned or group/world-writable.
- State is `cloud-jobs.json` (`SB_CLOUD_STATE`), 0600, atomic under a flock:
  200 jobs, dropping only finished or closed ones (never a pooled session's last),
  50 replies each, 16 KiB per reply, 5 MiB per reply file; no prompts or
  CLI output, except a reported session title, which is normally the session name. `sb
  jobs` projects it without network access. Replies are untrusted text.
  `sessions` is always a list: an older sb, which reads an object there, refuses
  the file rather than rewrite it. Older files load, their sessions as slot 1.
- Exit codes: 0; 1 launch, delivery, GitHub or `--wait` failure; 2 invalid
  input; 3 no eligible account; 4 no room; 5 ticket held. Tests use a fake `claude`, a local HTTP server
  and local repositories only.
