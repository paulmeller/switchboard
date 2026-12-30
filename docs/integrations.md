# Integrations

[Back to the README](../README.md). Setting up Grok Bot? Start with the
[Grok Bot guide](grok-bot.md).

## MCP server (`sb mcp`)

### Local MCP connector on macOS (Grok Bot)

Install Switchboard and find the executable.

```sh
brew install paulmeller/tap/switchboard
which sb
```

GUI apps may not inherit your shell's PATH. Use the absolute path from
`which sb` when adding a local stdio MCP connector in Grok Bot. Homebrew
typically uses `/opt/homebrew/bin/sb` on Apple Silicon and `/usr/local/bin/sb`
on Intel. The client starts the server, so you don't need launchd.
For MCP clients that take a JSON config:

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

### Checking the server and its tools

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

For read-only access, if your client lets you allow tools one at a time, allow
only `sb_route`, `sb_status`, `sb_usage` and `sb_jobs`. `sb_jobs` reads local state only; the others can contact providers. Status and usage
may refresh local caches and history. Login alone doesn't establish remaining
credits.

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

## Run other agents as ACP harnesses

The other direction also works: `sb` can be the ACP client and run a headless
job on an agent you configure, such as Pi through `pi-acp`, with
`sb headless <name> --prompt-file task.md`. See [ACP harnesses](harnesses.md).

## Job history and webhooks

`sb jobs` also lists [cloud Claude Code jobs](cloud.md) (`job` is `cloud`,
`repo` is `owner/name`), with `session_id`, `session_url` and `replies`. It reads
local state only: run `sb cloud poll` to fetch new replies. Reply text comes from
the remote session, so treat it as untrusted.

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

Set `[webhook]` in [config.example.toml](../config.example.toml)'s format, `SB_WEBHOOK_URL` or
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

## Agent guide

The agent guide lives in [skills/sb/SKILL.md](../skills/sb/SKILL.md); `sb help --agent` prints it.
