# Status and usage

[Back to the README](../README.md)

## Account health

`sb status` shows whether each account can run now, not only whether it is
signed in: `ok`, `cooldown (reason) until ...`, `out of credits`, `signed out`
or `unknown`. `ok` needs a quota reading
below `usage_exhausted_pct` (default 95) on every known window. JSON adds `health`,
`health_reason` and `health_until`; plain rows end `health=<value>`. Codex's own
account state (credits depleted, spend cap, usage not allowed) marks an account
out of credits even when its percentages look fine.

Launches without a terminal that hit a limit, having printed nothing but the
limit message, retry on the next account of the same family, unless you pinned one
(`--account` or `sb codex work`); Codex accounts stand in for each other only with `codex_account_hop = true`. Interactive
sessions are never restarted; the next launch skips the limited account.

Results are cached for `status_cache_ttl` (default 2 minutes), so a repeat
call returns immediately with `cached: true` and `cache_age_seconds`;
`sb status --refresh` probes again. Each account also shows the quota left
(`remaining_pct` and the window percentages and resets in JSON). Cooldowns are
always read live.

## Reading `sb usage`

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

## Claude usage

For `claude/work`, `claude/personal` and any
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

### Claude `statusLine` fallback

If the live read fails, `sb` uses the last
statusline snapshot. To record snapshots, add
`"statusLine": {"type": "command", "command": "sb statusline"}` to the
account's `settings.json`. Without a resolvable named profile
(`SB_ACTIVE_ACCOUNT`, matching `CLAUDE_CONFIG_DIR` or an argument) it records
nothing and exits 0, so the status line never fails.

## Grok usage

`sb` asks the Grok CLI itself, through `grok agent --no-leader
stdio` and the billing request behind Grok's own `/usage`. No prompt is sent and
no background service is needed or started. The weekly allowance fills
`weekly_used_pct` and `weekly_resets_at`, cached like Claude usage. That request
is an extension of the CLI rather than a documented contract, so a Grok release
can break it; the row then shows an error and null quota, never a guess.
