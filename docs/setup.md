# Install, sign-in and accounts

[Back to the README](../README.md)

## Install

**Homebrew** (macOS / Linux):

```sh
brew install paulmeller/tap/switchboard
```

**With Go (from a local clone):**

```sh
go install ./cmd/sb
```

**From source:**

```sh
git clone https://github.com/paulmeller/switchboard.git
cd switchboard
make ci          # builds ./build/sb (Linux/macOS)
make darwin      # cross-builds darwin/arm64
```

Building needs the Go version named in [go.mod](../go.mod). There are no
prebuilt binaries.

You also need the genuine CLIs you plan to launch (`claude`, `codex`, `agy`)
installed on your `PATH` and signed in through their own flows.

## Quick Start

Check what's installed and visible to `sb`:

```sh
sb doctor
sb status
sb usage
```

`sb doctor` exits `1` if any check fails, including a CLI you don't use.

Launch a specific tool (auto-selecting the best signed-in account in that
family, or pinning one):

```sh
sb claude
sb claude work -- --model sonnet
sb codex personal
sb agy
```

Or give `sb` a task and let it route to the best family and account:

```sh
sb --dry-run 'refactor the config parser'
sb 'implement the parser'
```

## Profiles & Accounts

Declare your accounts in `$XDG_CONFIG_HOME/switchboard/config.toml` (default
`~/.config/switchboard/config.toml` — see
[config.example.toml](../config.example.toml)). Each tool isolates profiles using
its own native mechanism — `sb` never reads or writes credential files:

| Tool | Account ID | How profiles isolate |
|---|---|---|
| `claude` | `claude/<name>` | `config_dir` -> `CLAUDE_CONFIG_DIR`, or `token_env` -> `CLAUDE_CODE_OAUTH_TOKEN` (strips `ANTHROPIC_API_KEY`) |
| `codex` | `codex/<name>` | `home` -> `CODEX_HOME` (defaults to `~/.codex-<name>`) |
| `agy` | `agy/<name>` | `home` -> isolated `HOME` + `XDG_*` dirs (or process `HOME` if omitted) |
| `grok` | `grok/<name>` | `home` -> isolated `HOME` + `XDG_*` dirs (or process `HOME` if omitted) |

How `sb` reads each tool's quota is covered in [Status and usage](usage.md).

**Finding `grok`:** `sb` uses the `grok` on `PATH`; if there is none, it looks
for an executable `grok` (or `grok.exe`) in `$GROK_HOME/bin`, then in
`.grok/bin` under the account's `home`, then under your home (normally
`~/.grok/bin/grok`). Status, doctor, launches and usage all follow this order. Other tools must be on `PATH`.

```toml
[[tool_accounts]]
id = "claude/client"
label = "Claude (client)"
plan = "Max"
token_env = "CLAUDE_OAUTH_TOKEN_CLIENT"   # or config_dir = "~/.claude-client"

[[tool_accounts]]
id = "codex/client"
label = "Codex (client)"
plan = "Pro"
home = "~/.codex-client"

[[tool_accounts]]
id = "agy/work"
label = "Antigravity (work)"

[[tool_accounts]]
id = "agy/second"
label = "Antigravity (second)"
home = "~/profiles/agy-second"
quota_pool = "shared-pool-id"
```

- **With no `[[tool_accounts]]` for a tool**, `sb` falls back to implicit
  defaults (`claude/{work,personal}` using `CLAUDE_OAUTH_TOKEN_1`/`2`,
  `codex/{work,personal}` using `~/.codex` / `~/.codex-personal`,
  `agy/personal` and `grok/cli`). Declaring any entry for a tool replaces its defaults.
- **Custom `claude` profiles** require either `config_dir` (isolated sign-in
  directory) or `token_env` (name of an exported env var).
- **Custom `codex` profiles** accept `home` (defaulting to
  `~/.codex-<profile>`).
- **Signing in:** Run `sb login <tool>/<profile>` (e.g. `sb login claude/client`,
  `sb login codex/client`, `sb login agy/second`) to create the profile's
  isolated directory and launch the genuine CLI's own login flow (`claude auth
  login`, `codex login`, or `agy`). For `claude`, the profile must use
  `config_dir`.

- **Claude usage** needs a named profile; see [Claude usage](usage.md#claude-usage).
- **Antigravity (`agy`)** uses one implicit `agy/personal` until you declare any
  `agy/...` entries. Accounts sharing a `quota_pool` share one allowance:
  automatic selection only ever considers the first configured member, so `sb`
  never hops to another pooled account for extra capacity.

### Per-account default flags

Account entries can set `default_args = ["-c", "model_reasoning_effort=high"]`.
Defaults precede launch arguments. A user flag overrides a default with the same
name, including `--flag=value`; for Codex `-c` and `--config`, the key before
`=` determines whether the flags match. Informational calls and status, usage and login probes skip defaults. Each account
accepts at most 16 nonempty strings, each at most 256 bytes, without NUL or
newlines.

```toml
[[tool_accounts]]
id = "codex/work"
default_args = ["-c", "model_reasoning_effort=high"]
```
