# `sb rex`: one Rex session per repo

[Back to the README](../README.md)

Each repo gets exactly one Rex session named by its lowercase slug; every job is
a named window inside it, teeing to `<log root>/<repo>/<job>.log`. A window whose
command exits 0 is closed; a failed one stays open until reviewed or reaped
(default 24h). Sessions are never destroyed. Rex labels are not unique, so
session/window/block IDs from `--json` are stored in a state file.

```sh
sb rex run --repo SLUG --job NAME [--cwd DIR] [--stdin FILE] [--detach] [--keep-failed 24h] -- CMD...
sb rex reap [--failed-ttl 24h]      # settle running jobs, close ok/expired windows
sb rex ls [--repo SLUG] [--json|--plain]
sb rex close --repo SLUG --job NAME [--force]
sb rex fold --repo SLUG --from OLD_SESSION --as NAME [--allow-running] [--kill-source]
```

One `CMD` argument is a shell snippet; several are shell-quoted. `sb rex run`
exits with the command's exit code (clamped to 125) and logs a `rex_job` decision
record containing only an argv hash (never the command text); use `--no-log` to skip.

Settings resolve as env var > `[rex]` in the sb config > built-in default:

| Setting | Env var | `[rex]` key | Default |
| --- | --- | --- | --- |
| Rex server (URL or host) | `SB_REX_SERVER` | `server` | none (required) |
| State file | `SB_REX_STATE` | `state` | `$HOME/.local/state/switchboard/rex-sessions.json` |
| Job log root | `SB_REX_LOG_ROOT` | `log_root` | `$HOME/rex-logs` |
| Rex binary | `SB_REX_BIN` | env only | `rex` on PATH |

```toml
[rex]
server = "https://rex.example.test"   # placeholder; use your own server
state = "~/.local/state/switchboard/rex-sessions.json"  # absolute or ~/
log_root = "~/rex-logs"
```

There is no built-in server. With none set, `run`, `reap`, `close` and `fold`
exit 2 before any side effect; `--dry-run` shows the plan with server `<unset>`,
and `ls` prints recorded state only (note on stderr). Read-only Rex calls
(`ls`, `window ls`, `block ls`, bounded `wait --for`) retry up to 3 times, 300ms
apart; mutating calls are never retried.
