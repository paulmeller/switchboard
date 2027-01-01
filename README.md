# Switchboard

![An octopus operator and robot agents, including Grok Bot, plugging cables into a vintage telephone switchboard](docs/banner.jpg)

[![ci](https://github.com/paulmeller/switchboard/actions/workflows/ci.yml/badge.svg)](https://github.com/paulmeller/switchboard/actions/workflows/ci.yml)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Let your agents do their heavy work on the AI subscriptions you already pay for.

Switchboard (`sb`) gives an agent one command for all your coding harnesses and accounts: Claude Code, Codex, Antigravity, Grok, and any other harness that speaks ACP. The agent can see how much quota each account has left (built-in tools only), start a job on the right one, and collect the result.

Agents can drive `sb` from the shell, over MCP, or over ACP (Agent Client Protocol). ACP support is early and text-only.

## Why I built it

I had two Claude subscriptions, two Codex subscriptions, plus Gemini and Grok, each with its own limits. I wanted one tool that knew which accounts had room and could send work there.

It turned out to be most useful for my agents. My Grok Bot agents run `sb` on their own cloud computer. When I ask for a code change, an agent writes a brief and hands the whole job to Claude Code or Codex through `sb`. That covers the edit, the build, the tests and the pull request. The agent reads the result instead of doing every step itself, so most of the work lands on subscriptions I already have.

## How it works in practice

```sh
# 1. The agent checks what's left on every account.
sb usage --json

# 2. It hands over the whole job. sb picks a Claude account with room.
sb headless claude --cwd ~/code/app --prompt-file brief.md --yes

# Or the agent names the account itself.
sb headless codex work --cwd ~/code/app --prompt-file brief.md --yes

# 3. It checks how its jobs went.
sb jobs --json
```

`--yes` lets the CLI edit files and run commands without asking, by passing its
approval or sandbox bypass flags, so use it only where that is acceptable.
Without it `sb` adds no bypass flag, and the run may not be able to make changes.
A harness like Pi that doesn't ask permission can edit files either way; see
[ACP harnesses](docs/harnesses.md).

The same flags work for every tool. `sb` starts the provider's own CLI with your own sign-in. There's no proxy, no hosted service, and `sb` keeps no copy of your credentials.

## Built for agents that delegate

- **Second opinions.** `sb council` sends one prompt to Claude, Codex and Antigravity in parallel and returns every answer, optionally checked against a JSON schema.
- **Build and review.** `sb critic` has one model do the work and another review it, for up to two rounds, before anything comes back to your agent.
- **Wake-ups instead of polling.** `sb` can call a webhook when a job finishes, fails or needs input.
- **Safe retries.** Give an `sb exec` or `sb rex run` job a request ID and a retry returns the original result instead of running it twice.
- **Work spread across accounts.** Add several accounts for the same provider and `sb` stripes jobs across them. It uses quota that's about to reset first, then the account with the most room left. If an account hits its limit mid-job, `sb` can continue the job on another one.
- **Models by importance.** `--tier critical`, `normal` or `chore` picks a model to match the job, on the account with room, and drops a tier when none has any. `--tier top` is only ever used when you ask. Off by default; set `tier_routing = true` to use it for every launch. See [Tiers](docs/routing.md#tiers---tier).
- **One binary, no desktop app.** Run it on your agent's own computer, or connect to it on your Mac over MCP.

## Grok Bot

Run `sb` on the Bot's own
[cloud computer](https://docs.grok.com/grok-bot/security/bot-computers). Ask the
Bot:

> Install switchboard from https://github.com/paulmeller/switchboard on your
> computer, then run `sb doctor` and `sb status`.

Install and sign in to the coding CLIs you want to use on that computer. Your
usual `claude` sign-in is not picked up automatically, so follow
[Sign in to your accounts](docs/setup.md#sign-in-to-your-accounts).

To install on your own Linux or macOS machine instead:

```sh
brew install paulmeller/tap/switchboard
sb doctor
sb status
sb --dry-run 'fix the flaky parser test'   # show the pick; launch nothing
```

An agent can also use `sb mcp`, for example to reach `sb` on your Mac. Adding the
connector inside the Grok Bot app wasn't tested. See the
[Grok Bot guide](docs/grok-bot.md) for connector steps, permission levels and
building from source.

## Rex

[`sb rex`](docs/rex.md) keeps one Rex session per repo and runs each job as a
named window in it, using a Rex server you provide.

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
- **Headroom is compared within a family,** not across all your accounts, unless
  the job has a `--tier`.
- **Handoff is not a resumed session.** The next CLI starts from a briefing.
- **`sb headless` without `--yes` is not a guaranteed read-only mode.**
- Reset times are shown in Australia/Sydney time.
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

## Docs

| Topic | Page |
| --- | --- |
| Install, accounts, profiles, sign-in, default flags | [Setup](docs/setup.md) |
| Grok Bot and its MCP connector | [Grok Bot guide](docs/grok-bot.md) |
| `sb status`, `sb usage` and where the numbers come from | [Status and usage](docs/usage.md) |
| How an account is chosen, rules, classifier, pins, `--tier`, `--stop-at`, `--tag`, `sb pick`, `sb models`, decision log | [Routing](docs/routing.md) |
| Automatic cooldowns and mid-task handoff | [Cooldowns and handoff](docs/handoff.md) |
| `sb headless`, `sb council`, `sb critic`, request IDs, exit codes | [Running jobs](docs/running.md) |
| MCP server, ACP (Agent Client Protocol) agent, job history, webhooks, agent guide | [Integrations](docs/integrations.md) |
| Headless jobs on other ACP harnesses, such as Pi | [ACP harnesses](docs/harnesses.md) |
| `sb rex` | [Rex](docs/rex.md) |

Reporting commands take `--json` and `--plain` for scripts.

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
