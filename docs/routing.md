# Routing, guardrails and the decision log

[Back to the README](../README.md)

## How a run works

1. **Choose a family.** A pin wins. Otherwise your `[[rules]]` (substring
   matches) and `default` decide; the default is `codex`. An optional external
   classifier can choose instead if you give it a key. `sb` does not otherwise
   judge which model suits a task; you can say how important it is with
   [`--tier`](#tiers---tier).
2. **Choose an account** in that family by remaining quota (see below). If none is
   eligible, fall back to another family (Claude, then Codex). Antigravity is
   used only when selected. Grok is treated as metered and needs to be selected
   or enabled with `allow_metered_fallback`.
3. **Launch the genuine CLI** as a child process, with that account's
   environment (`CLAUDE_CONFIG_DIR`, `CODEX_HOME` or an isolated `HOME`).
4. **Watch for limits.** A limit sets a local cooldown so the next pick skips
   that account.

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

### Quota defaults and an example

**Picks by remaining quota.** It reads each account's weekly and 5-hour usage
from the CLI itself where it can. Within a family (Claude, Codex and so on),
quota that is about to reset is used first (by default, a reset within 6 hours
with at least 10% left), then the account with the most headroom. Accounts at
95% or more, in cooldown or signed out are skipped.

Example output (0.1.12, simulated accounts):

```console
$ sb status --refresh
Tool    Account   Health   Left  Login      Cooldown  Age  Domain  Note
claude  work      ok       80%   signed-in  -         0s   -       -
claude  personal  ok       45%   signed-in  -         0s   -       -
codex   work      ok       70%   signed-in  -         0s   -       -
codex   personal  ok       40%   signed-in  -         0s   -       -

$ sb --dry-run 'fix the flaky parser test'
codex/personal	codex	rules	null	null	expiring soon: resets 14:31 AEDT, 40% left	rules: no key
```

`codex/personal` wins although `codex/work` has more left, because its weekly
quota resets within a few hours and would otherwise go unused. A dry run also
lists every candidate, which is omitted here.

## Tiers: `--tier`

Give a job an importance and `sb` picks the model as well as the account:

```sh
sb --tier critical exec 'fix the payment bug'
sb --tier chore headless codex --prompt-file brief.md
sb --dry-run --tier critical run 'fix the payment bug'   # show the choice only
```

| Tier | Claude | Codex | Antigravity |
| --- | --- | --- | --- |
| `top` | `claude-fable-5-2` | `gpt-6.3-astra` | - |
| `critical` | `claude-opus-5-5` | `gpt-6.2-sol` | `gemini-4-neon-high` |
| `normal` (default) | `claude-sonnet-5-5` | `gpt-6.1-terra` | `gemini-helium-high` |
| `chore` | `claude-haiku-5-5` | `gpt-6-luna` | - |

**Turning it on.** Without `--tier`, launches behave as before: no model is added
and the 95% cap applies. To route every launch by tier, set this in the config;
jobs without `--tier` are then `normal`:

```toml
tier_routing = true
tier_stop_at_pct = 80       # default

[tiers.critical]            # optional; replaces single entries of the table
codex = "gpt-6.2-sol"
agy = ""                    # empty: no Antigravity in this tier
```

The built-in table is `tierModels` in `internal/config/tiers.go`.

**How it chooses**

- `sb run`, `sb exec` and bare tasks compare the accounts of every tool in the
  tier together. `[[rules]]`, `default` and the classifier are not used, so no
  task text goes to a classifier. `sb claude|codex|agy` and `sb headless <tool>`
  stay within that tool. Grok is in no tier.
- Quota about to reset goes first, then the most headroom, as
  [above](#quota-defaults-and-an-example). The Codex primary rule, quota pools
  and cooldowns still apply.
- Accounts at 80% or more, or with unknown usage, are skipped. An explicit
  `--stop-at` replaces the 80%.
- **Downgrades:** if no account in the tier is eligible, the job drops one tier
  (top, critical, normal, chore) and says so on stderr. It never moves up, and
  `top` is used only when you pass `--tier top`. Nothing left at `chore` exits `3`.
  A handoff after a limit follows the same rule, starting from the tier in use.
- **Pins** keep their account, and the tier picks its model. The 80% cut does not
  apply to a pin; an explicit `--stop-at` does, and can lower the tier.
- **Your own `--model` wins.** It is never replaced or downgraded, but the 80%
  cut still applies. The same goes for a Codex `--profile`, `--oss` or
  `model_provider`. A model in an account's `default_args` is replaced.

**The Fable pool.** Claude Fable has its own weekly quota. At `top`, a Claude
account is judged on its Fable week; in the other tiers, on the all-models week.
Neither hides the other. The 5-hour window counts for both. If the Fable week
can't be read, Claude is skipped at `top`. When a tiered run hits a Fable limit,
`sb` sets no cooldown, so the account's other models stay usable. Any other limit
still cools the whole account, including its Fable quota.

**Seeing the choice.** A dry run prints the account, then `tier=` (requested),
`tier_used=` and `model=`; `--json` has `tier`, `tier_used`, `model` and
`downgrades`. `tier_used` is null when you named the model. To see a downgrade
without waiting for a real limit, from a checkout of this repo:

```console
$ sb --config docs/examples/tier-downgrade.toml --no-log --dry-run --tier critical claude work
sb: tier critical: no model for claude; downgraded to normal
claude/work	pinned account; usage selection bypassed	tier=critical	tier_used=normal	model=claude-sonnet-5-5
```

`--tier` does not apply to `council`, `critic`, `classify`, `pick` or ACP
harnesses. MCP `sb_exec` and `sb acp` cannot pass it, but with
`tier_routing = true` their jobs run as `normal`.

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
