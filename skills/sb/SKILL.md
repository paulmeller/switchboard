---
name: sb
description: Use this when you need to run a coding agent (Claude, Codex, Grok, Antigravity) through switchboard (sb): routing, pinning an account, checking status and usage, ACP, cooldowns and handoff, and handling exit codes.
---

# Switchboard agent guide

```sh
# Run a task headlessly; sb selects the family and account.
sb exec 'implement the parser'
# Preview the pick and candidates without launching or writing a decision log.
sb --dry-run --no-log exec 'implement the parser'
# Pin a headless run to one account (SB_ACCOUNT also sets the pin).
sb --account codex/work exec 'implement the parser'
# Preview a positional profile pin on a family command.
sb --dry-run --no-log codex personal
# Launch interactively with a pinned profile and pass arguments to Claude.
sb claude personal -- --model sonnet
# Inspect logins, cooldowns and usage.
sb status
sb usage --json
# Inspect or clear a local cooldown.
sb cooldown codex/work
sb cooldown codex/work --clear
# Serve an ACP agent over stdio.
sb acp
```

`sb exec` uses headless CLI modes: `claude -p`, `codex exec`, `agy --print`,
 or `grok -p`. Rules or the optional classifier choose a family; eligible
signed-in accounts outside cooldown are ranked by headroom, with expiring
quota sometimes preferred. Unknown usage is eligible. A dry run may append a
decision log unless `--no-log` is set. Bare `sb 'task'` and `sb run 'task'`
launch interactively. A classifier can send task text to its configured endpoint.

Global flags belong before family commands: arguments after the family name are
passed to the CLI, except a leading configured profile pins that account. Use
`--` to pass subsequent arguments unchanged. `sb codex personal` is an
interactive/passthrough launch, not `sb exec`; use `--account` for a pinned
headless run. Pinned runs never hand off.

`sb status --plain` has tab-separated tool, profile, login (`signed-in`,
`signed-out`, `unknown`), diagnostic (`-` if none), and cooldown (`-` or
`cooldown until ...`) columns. JSON has `accounts[]` with `login_ok`, `error`,
`cooldown_until`, `cooldown_kind`, `cooldown_source`, and `cooldown_set_by`.
Login status does not imply usable credits.

`sb usage --plain` rows have tool, profile, `weekly=<pct>`, `five_hour=<pct>`,
and status. JSON `accounts[]` includes `weekly_used_pct`, `five_hour_used_pct`,
`weekly_resets_at`, `five_hour_resets_at`, `login_ok`, `error`, `source`, and
`extra`. Null means unknown, not zero. Sources include read-only live usage and
cached snapshots; unavailable data stays null. Grok CLI can't report plan usage
headlessly. Claude Ultra may show `five_hour=none (Ultra)`.

ACP clients such as Zed can use sb as an agent; each prompt is a routed `sb exec`
run and replies stream as `agent_message_chunk` text. In Zed `settings.json`:

```json
{"agent_servers": {"switchboard": {"type": "custom", "command": "sb", "args": ["acp"], "env": {}}}}
```

`--account` applies; `--dry-run` is rejected with exit 2. Failed runs return
JSON-RPC error -32603 with a safe reason. ACP is text only: no tool calls or
permissions.

When a launched CLI hits a rate or usage limit, sb sets a cooldown and skips
cooled accounts for automatic selection. An `sb exec` job can continue on the
next account with a briefing (default `max_handoffs = 2`). With
`[handoff] codex_account_hop = false` (default), while the first configured
Codex account (primary, `codex/work` by default) is cooled or exhausted at
`usage_exhausted_pct` (default 95), no Codex account is automatically picked
for new runs or handoffs. Setting it to true allows that; pins are unaffected.

Exit codes:

- `0`: success; use the output.
- `1`: sb operational failure or a child exit of 1. Read sb's `sb: ...` stderr
  lines for the account and reason where available, and check `sb status`.
- `2`: invalid arguments or config; fix the command or config before retrying.
- `3`: no eligible signed-in account was launched. Run `sb status` and
  `sb usage --json`; wait for a cooldown/reset or pin another signed-in account
  with `--account`.
- Other codes are the child's own exit status, such as 128 plus a signal.

After a launch, sb returns the last child's status, including after a limit hit
with no handoff target. A child can itself return 2 or 3; inspect stderr and
context to distinguish that from sb's own errors.
