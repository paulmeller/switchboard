# Cooldowns and handoff

[Back to the README](../README.md)

## Automatic cooldowns

When a CLI launched by `sb` hits a rate or usage limit, that account is put on
cooldown until it resets, and `sb` says so on stderr:

```
sb: claude/work hit its usage limit; cooldown until 15:00 AEDT (from claude output)
```

`sb` still exits with the CLI's own status. Cooldown detection stores nothing the
CLI printed. (Separately, `--client-request-id` keeps a run's output for
[replay](running.md#retrying-launches-and-targeting-a-machine).)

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
whole account. Clear it if you want to keep using another model. The exception is
a Fable limit in a run [routed by tier](routing.md#tiers---tier), which sets no
cooldown.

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

If the account running `sb exec` (or MCP `sb_exec`, or an [ACP](integrations.md#use-sb-as-an-acp-agent)
prompt) hits a rate or usage limit, `sb` sets the cooldown as above and
continues the job on the next account. An unpinned `sb headless` run does the
same within its family. Handoff is on by default (`enabled = true`,
`max_handoffs = 2`).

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
- `sb` never writes the briefing to disk, and writes a run's output only if you
  pass `--client-request-id`. The briefing is a command-line argument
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
