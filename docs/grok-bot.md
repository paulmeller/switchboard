# Grok Bot

[Back to the README](../README.md)

You can run `sb` in the Bot's shell on its own computer, or add `sb mcp` as a
connector.

## Run `sb` on the Bot's Linux computer

The simplest path is to ask the Bot to install `sb` on its
[cloud computer](https://docs.grok.com/grok-bot/security/bot-computers), then
ask it to run `sb` commands in its shell. For example:

> Install switchboard from https://github.com/paulmeller/switchboard on your
> computer, then run `sb status`.

The alternative is the [connector below](#add-the-sb-mcp-connector), using the
full path to the binary. `sb` runs there with Claude Code and other coding CLIs
installed and signed in on that computer; see
[Sign in](setup.md#sign-in-to-your-accounts).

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

## Add the `sb mcp` connector

`sb mcp` is a local stdio MCP server, so Grok Bot can ask which account to use,
check quota and hand tasks to your coding CLIs. Adding the connector inside the
Grok Bot app wasn't tested. The connector steps follow the public Grok Bot docs
as of 30 December 2026.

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
MCP clients are in [Integrations](integrations.md#mcp-server-sb-mcp).
