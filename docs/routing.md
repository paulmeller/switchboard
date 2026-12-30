# Routing, guardrails and the decision log

[Back to the README](../README.md)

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
     unless `codex_account_hop = true` (see [Mid-task handoff](handoff.md#mid-task-handoff)).
4. **Headless & Grokbot MCP integration:**
   - `sb exec "<task>"` runs the selected CLI non-interactively (`claude -p`,
     `codex exec`, `agy --print`, or `grok -p`) so scripts and orchestrators
     can spread work across your flat-rate subscriptions instead of spending
     metered API tokens.
   - `sb mcp` serves [local stdio MCP tools](integrations.md#mcp-server-sb-mcp),
     including `sb_council` and `sb_jobs`. Run `sb mcp check` to verify the configuration and handshake.
5. **Cooldowns:** cooled accounts are skipped by automatic selection. `sb` sets
   them itself when a launch hits a limit
   (see [Automatic cooldowns](handoff.md#automatic-cooldowns)).
6. **Handoff:** a headless job that hits a limit continues on the next account
   (see [Mid-task handoff](handoff.md#mid-task-handoff)).

## Guardrails: `--stop-at`, `--tag`, `--watch`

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

## Picking an account without launching (`sb pick`)

`sb pick claude` prints the next eligible account, such as `claude/personal`.
`sb pick codex --min-headroom 20 --json` returns the selection and normalized
usage in JSON. The minimum is 0–100; unknown usage is eligible only at 0.
Selection follows routing eligibility and ranking, ignores all pins, and writes
no state. Exit codes are 0 for a pick, 2 for invalid input, and 3 if none is eligible.

## Models

```sh
sb models codex work
sb models claude --json
```

Codex, Grok and Antigravity lists are read live from the CLI. Claude has no
listing command, so its list is maintained in `sb` and labelled `static`. Set
`models = ["..."]` on a `[[tool_accounts]]` entry to replace a list. A launch
asking for a model that a live or configured list lacks fails fast with exit `2`
and the supported names; `--no-model-check` skips that.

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
