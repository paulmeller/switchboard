# switchboard

![An octopus operator and robot agents, including Grok Bot, plugging cables into a vintage telephone switchboard](docs/banner.jpg)

[![ci](https://github.com/paulmeller/switchboard/actions/workflows/ci.yml/badge.svg)](https://github.com/paulmeller/switchboard/actions/workflows/ci.yml)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

`sb` is a command-line tool that launches the Claude Code, Codex, Antigravity
and Grok CLIs you already have installed and signed in, and picks which of your
subscription accounts runs each task. It is for people who have more than one of
these subscriptions and don't want to check by hand which one has quota left.

```sh
sb 'fix the flaky parser test'    # pick a CLI and account, start it interactively
sb exec 'implement the parser'    # same, headless; can continue elsewhere on a limit
sb claude                         # pick among your Claude accounts only
sb codex personal -- --version    # pin codex/personal and pass arguments through
sb status                         # which accounts can run right now
```

Linux and macOS.

## What it does

**Picks by remaining quota.** It reads each account's weekly and 5-hour usage
from the CLI itself where it can. Within a family (Claude, Codex and so on),
quota that is about to reset is used first (by default, a reset within 6 hours
with at least 10% left), then the account with the most headroom. Accounts at
95% or more, in cooldown or signed out are skipped.

**Hands off mid-task.** If an unpinned `sb exec` job hits a rate or usage limit,
`sb` cools that account down and continues the job on the next one, with a
briefing: your original task, `git status`, `git diff --stat` and the last lines
of output. This is on by default, and the next account may belong to a different
company.
Read [Privacy and provider terms](#privacy-and-provider-terms) first.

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

## Setup

### 1. Install

```sh
brew install paulmeller/tap/switchboard
```

Or from a clone, with Go (version in [go.mod](go.mod)):

```sh
git clone https://github.com/paulmeller/switchboard.git
cd switchboard
go install ./cmd/sb
```

### 2. Sign in to your accounts

Install the CLIs you want to use (`claude`, `codex`, `agy`, `grok`) and put them
on your `PATH`. `sb` does not install them or supply accounts.

- **Codex, Antigravity, Grok:** your normal sign-in is picked up as `codex/work`,
  `agy/personal` and `grok/cli`. A second Codex account lives in
  `~/.codex-personal`; sign it in with `sb login codex/personal`.
- **Claude:** your usual `claude` sign-in is not picked up. With no Claude
  entries in the config, `claude/work` and `claude/personal` take tokens from
  `CLAUDE_OAUTH_TOKEN_1` and `CLAUDE_OAUTH_TOKEN_2`. To give each account its
  own sign-in directory instead, which also lets `sb` read its quota, add this
  to `~/.config/switchboard/config.toml`:

```toml
[[tool_accounts]]
id = "claude/work"
config_dir = "~/.claude-work"

[[tool_accounts]]
id = "claude/personal"      # leave this out if you have one Claude account
config_dir = "~/.claude-personal"
```

```sh
sb login claude/work        # runs the genuine `claude auth login` for that directory
sb login claude/personal
```

Token variables, more accounts and Antigravity profiles are covered in
[Install, sign-in and accounts](docs/setup.md).

### 3. Check, then try a dry run

```sh
sb doctor                                  # binaries and local prerequisites
sb status                                  # health, quota left, login per account
sb --dry-run 'fix the flaky parser test'   # show the pick; launch nothing
```

`doctor` and `status` can exit `1` just because a CLI or default account you
don't use is not set up.
Drop `--dry-run` to run the task.

## How it works

1. **Choose a family.** A pin wins. Otherwise your `[[rules]]` (substring
   matches) and `default` decide; the default is `codex`. An optional external
   classifier can choose instead if you give it a key. `sb` does not otherwise
   judge which model suits a task.
2. **Choose an account** in that family by remaining quota, as above. If none is
   eligible, fall back to another family (Claude, then Codex). Antigravity is
   used only when selected. Grok is treated as metered and needs to be selected
   or enabled with `allow_metered_fallback`.
3. **Launch the genuine CLI** as a child process, with that account's
   environment (`CLAUDE_CONFIG_DIR`, `CODEX_HOME` or an isolated `HOME`).
4. **Watch for limits.** A limit sets a local cooldown so the next pick skips
   that account.

Details: [Routing](docs/routing.md), [Cooldowns and handoff](docs/handoff.md),
[Status and usage](docs/usage.md).

## Grok Bot

`sb mcp` is a local stdio MCP server, so Grok Bot can ask which account to use,
check quota and hand tasks to your coding CLIs. Adding the connector inside the
Grok Bot app wasn't tested. The connector steps follow the public Grok Bot docs
as of 30 December 2026.

### Add the `sb mcp` connector

1. Find the absolute path to `sb` (`which sb`) on the computer that will run it,
   and check it there with `sb mcp check`.
2. In the Grok Bot desktop app, open **Connect apps** from the sidebar and choose
   **Add a custom connector** at the bottom.
3. Enter a **Name**, such as `switchboard`, and pick **Type: Command**.
4. Set **Command** to the path from step 1 and **Arguments** to `mcp`.
5. Choose **Add plugin**.

You can also [ask a Bot to add it for you](https://docs.grok.com/grok-bot/computer-and-apps).

Where the command runs matters, because `sb` uses the CLIs and sign-ins on that
machine. The [Grok Bot MCP docs](https://docs.grok.com/grok-bot/mcp) say a local
command runs on the Bot's cloud computer and is available to every Bot on your
account. The
[Local Connectors announcement](https://x.com/kiaraplds/status/2135727970148847800)
(23 December 2026) says Bots can also use MCP tools running on your own
computer: add a custom connector (or add one in chat and confirm the approval
card), point it at a local command or localhost server and choose its permission
level. Each connection is pinned to the machine where you added it.

`sb_exec` and `sb_council` run coding CLIs that can change files, so choose the
permission level with that in mind. The tool list and a JSON config for other
MCP clients are in [Integrations](docs/integrations.md#mcp-server-sb-mcp).

### Run `sb` on the Bot's Linux computer

The simplest path is to ask the Bot to install `sb` on its
[cloud computer](https://docs.grok.com/grok-bot/security/bot-computers), then
ask it to run `sb` commands in its shell. For example:

> Install switchboard from https://github.com/paulmeller/switchboard on your
> computer, then run `sb status`.

The alternative is the connector above, using the full path to the binary. `sb`
runs there with Claude Code and other coding CLIs installed and signed in on
that computer; see [Sign in](#2-sign-in-to-your-accounts).

These build commands were run on a Grok Bot computer (Debian 13 x86_64). They
need Go, which may not be installed.

```sh
git clone --depth 1 https://github.com/paulmeller/switchboard.git
cd switchboard
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/sb" ./cmd/sb
"$HOME/.local/bin/sb" --version
"$HOME/.local/bin/sb" mcp check
```

If Homebrew is already installed, `brew install paulmeller/tap/switchboard` also
works. The docs say manually installed packages should be treated as
replaceable, and an update, Recover or Reset removes installed apps and
packages, so be ready to reinstall.

## More features

| Feature | Docs |
| --- | --- |
| Accounts, profiles, sign-in, default flags | [Setup](docs/setup.md) |
| `sb status`, `sb usage` and where the numbers come from | [Status and usage](docs/usage.md) |
| Rules, classifier, pins, `--stop-at`, `--tag`, `sb pick`, `sb models`, decision log | [Routing](docs/routing.md) |
| Automatic cooldowns and mid-task handoff | [Cooldowns and handoff](docs/handoff.md) |
| `sb headless`, `sb council` (compare replies), `sb critic` (build and review), request IDs, exit codes | [Running jobs](docs/running.md) |
| MCP server, ACP agent (for editors such as Zed), job history, webhooks, agent guide | [Integrations](docs/integrations.md) |
| `sb rex`, one Rex session per repo | [Rex](docs/rex.md) |

Reporting commands take `--json` and `--plain` for scripts.

## Limitations, and what it isn't

- **Not a source of credits.** You bring your own subscriptions and sign-ins.
- **Not a proxy or API gateway.** It starts the provider's CLI, which talks to
  the provider itself. It does not emulate a subscription API.
- **Signed in does not mean quota is left.** Where usage can't be read it is
  reported as unknown, not guessed. Unknown accounts can still be picked, ranked
  after known ones; `--stop-at` refuses them.
- **Usage reading can break.** It depends on CLI output and interfaces, such as
  the text of Claude's `/usage` and an undocumented Grok extension. A CLI release
  can change them. The same applies to recognising limit messages.
- **Headroom is compared within a family,** not across all your accounts.
- **Handoff is not a resumed session.** The next CLI starts from a briefing.
- **`sb headless` without `--yes` is not a guaranteed read-only mode.**
- Reset times are shown in Australia/Sydney time.
- ACP support is an early, text-only spike.
- It is pre-1.0, with no prebuilt binaries.

## Privacy and provider terms

- **Sign-ins stay with the CLIs.** `sb` does not read the contents of their
  credential files or keep its own token store. For a `token_env` account it
  passes your environment variable to `claude`.
- **Classifier:** if a classifier key is found (`TYPESAFE_API_KEY` by default),
  routing a task sends its text to the classifier endpoint, including on a dry
  run. Set `[classifier] provider = "off"` to prevent that.
- **Handoff:** the briefing, including your task, previous output and changed
  file names, goes to the next account's provider, which may be a **different
  company**. By default a Claude job can also continue on another of your Claude
  accounts. Set `[handoff] enabled = false` to turn handoff off. It does not
  apply to pinned or interactive launches.
- **`sb council` and `sb critic`** send your prompt to every CLI you include.
- **Kept locally:** the decision log stores task text unless you pass `--no-log`
  or set `redact_task = true`. If you use request IDs, run output is stored for
  replay.
- **Provider terms are your responsibility.** This is not a way around rate
  limits. In [openai/codex#20884](https://github.com/openai/codex/issues/20884)
  an OpenAI staff member wrote: "You should not be using multiple accounts to
  circumvent the rate limits of your subscription plan." So
  `codex_account_hop` is `false` by default: while your first Codex account is
  limited, `sb` does not automatically pick another Codex account, for new runs
  or handoffs. Check every provider's terms before using multiple accounts.

## Credits

The "hand off, don't restart" briefing follows
[mustikon/cli-relay](https://github.com/mustikon/cli-relay) (Apache-2.0).
[gabi200/crossagent](https://github.com/gabi200/crossagent) explores similar
rerouting ideas; no code was taken from either.

## Development

```sh
make ci          # format check, vet, tests, and local build
make darwin      # cross-compile darwin/arm64
```

See [SPEC.md](SPEC.md) for the full technical contract and safety invariants.

## License

MIT — see [LICENSE](LICENSE).
