# ACP harnesses

[Back to the README](../README.md)

`sb` can run a headless job on any agent that speaks
[ACP](https://agentclientprotocol.com/) (Agent Client Protocol) over stdio. You
name the agent and its launch command; `sb` starts it, acts as its ACP client,
sends your prompt and prints the reply.

This is the opposite direction from [`sb acp`](integrations.md#use-sb-as-an-acp-agent),
where an editor is the client and `sb` is the agent.

## Configure

In `~/.config/switchboard/config.toml`:

```toml
[[acp_harnesses]]
name = "pi"
command = ["pi-acp"]  # https://github.com/svkozak/pi-acp
timeout = "30m"       # optional; default 30m, at most 24h
```

| Key | Rules |
| --- | --- |
| `name` | Lowercase letters, digits, `_` and `-`, starting with a letter, at most 64. Must be unique, and not `claude`, `codex`, `agy`, `grok` or an `sb` command name. |
| `command` | Array of strings: the program and its arguments, at most 64. Run directly, with no shell, so there is no `~`, variable or glob expansion (a leading `~/` in the program is the one exception). The program is a name on `PATH`, an absolute path or a `~/` path. |
| `timeout` | Bound on one whole run. |

Unknown keys are rejected, and any invalid entry makes `sb` exit 2.

`sb` has no settings for a harness's keys or sign-in. Set up the harness with
its own tools. Don't put a key in `command`: `--dry-run` prints it and it is
visible in the local process list.

## Use

[`pi-acp`](https://github.com/svkozak/pi-acp) adapts the
[Pi](https://github.com/earendil-works/pi) coding agent to ACP. Install both as
its README describes, and sign in or set a model provider key for Pi. Then:

```sh
sb doctor                                              # is the command on PATH?
sb --dry-run headless pi --prompt-file task.md         # print, do not run
sb headless pi --cwd ~/code/app --prompt-file task.md  # refuse permission requests
sb headless pi --prompt-file - --yes < task.md         # approve them
```

The reply text (`agent_message_chunk`) goes to stdout. `sb` diagnostics and the
harness's stderr go to stderr. Thoughts, tool calls, diffs and plans are not
shown.

Exit status:

| Status | Meaning |
| --- | --- |
| 0 | The turn ended (`end_turn`). A refused permission request can still end this way. |
| 1 | The harness did not start, failed, needs sign-in, timed out or stopped early (`max_tokens`, `max_turn_requests`, `refusal`, `cancelled`). |
| 2 | Invalid input or config. |
| 3 | `--stop-at` was given. |
| 128+n | `sb` got SIGINT, SIGQUIT, SIGTERM or SIGHUP. |

Runs appear in [`sb jobs`](integrations.md#job-history-and-webhooks), send
webhooks like other headless runs, and are added to the decision log with the
harness name as `family`, an empty `account` and no task text.

## Permissions

Without `--yes`, `sb` answers every `session/request_permission` with
`cancelled`. With `--yes` it selects an `allow_once` option, else
`allow_always`; a request with neither is still cancelled. A harness may use
these requests for general multiple-choice questions, in which case `--yes`
takes the first option marked as an allow.

**`sb` can only gate what the harness asks about.** It is not a sandbox. The
harness is an ordinary process with your user's access to files, commands and
the network. **Pi runs its tools without asking for ACP permission**, so `sb`
cannot stop it editing files or running commands, with or without `--yes`.
`pi-acp` sends permission requests only for confirm and select dialogs raised by
Pi extensions. Restrict Pi in Pi, or run it somewhere you can afford to lose.

`sb` offers the harness no ACP file system or terminal methods and passes it no
MCP servers.

The harness inherits `sb`'s environment, except the webhook URL and signing key,
`SB_ACTIVE_ACCOUNT` and the variables that feed `sb`'s Claude accounts
(`CLAUDE_OAUTH_TOKEN_1`, `CLAUDE_OAUTH_TOKEN_2` and any `token_env`). Other keys
in your environment, such as a model provider's API key, do reach it.

## Selection and quota

- A harness runs only when you name it in `sb headless`. No rule, default, pin,
  classifier, fallback or `allow_metered_fallback` selects one.
- Nothing hands off to or from a harness. A harness that hits a limit fails, and
  `sb` sets no cooldown.
- Its quota is unknown. It may be metered and billed by your model provider.
  `--stop-at` therefore always refuses it with exit 3, including `--dry-run`.

## In and out of v1

| Surface | v1 |
| --- | --- |
| `sb headless <name> --prompt-file` with `--cwd`, `--yes`, `--dry-run`, webhooks | In |
| `--stop-at` | In: always refuses |
| `sb doctor` (command found) | In |
| `sb jobs`, decision log | In |
| `sb schema` (described in `headless_contract`) | In |
| A profile, `--account`, `--model`, `--tag` | Out: exit 2 |
| Interactive launches (`sb pi`, task routing, `sb run`, `sb exec`) | Out |
| `sb status`, `sb usage` | Out: harnesses are not listed |
| `sb council`, `sb critic`, `sb pick`, `sb models`, `sb login`, `sb cooldown` | Out |
| `sb mcp` tools, `sb acp`, `sb rex` | Out: none can select a harness |
| Automatic routing, fallback and handoff | Out |

## Limits

- One prompt per run. No session loading, follow-up turns, modes, model
  selection, authentication or MCP server passthrough.
- Text prompts only, at most 1 MiB.
- Setup (`initialize` and `session/new`) is bounded to 60s, the run to
  `timeout`, and each line from the harness to 8 MiB.
- On timeout or a signal, `sb` sends `session/cancel`, closes stdin, then sends
  SIGTERM and SIGKILL to the harness's process group, 2s apart. A descendant
  that moves itself to another process group is not reached, and killing `sb`
  with SIGKILL skips all of this.
- The harness does not run attached to your terminal, so it cannot prompt you.

## What was tested

With `pi-acp` 0.0.36 (30 December 2026) and no keys: `initialize` succeeded;
`session/new` failed with a "could not start pi" error when Pi was not installed,
and with "authentication required" with Pi 1.12.0 installed. `sb` reported both
and exited 1. A prompt turn on a signed-in Pi has not been tested. The full
prompt flow was tested against `sb acp` with a stand-in CLI, and against fake
agents.

On 30 December 2026, real headless jobs through
`@agentclientprotocol/claude-agent-acp` 0.120.1 completed successfully. With
the adapter configured in the test directory to ask for permission, `sb`
refused a file-write permission request without `--yes` and allowed one with
`--yes`. With no mode configured, the adapter started in auto mode and wrote a
file without sending a permission request, even though `--yes` was not passed.
