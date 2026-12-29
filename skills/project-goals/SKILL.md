---
name: project-goals
description: Use when deciding whether Switchboard (sb) work is done or worth doing, or when you need the success metric, baseline or target for the project or one of its subsystems.
---

# Switchboard project goals

> **Approved by Paul on 29 Dec 2026:** this skill, including the "don't get
> worse" targets. Everything marked TBD, and the outcome metrics, are still
> open. Coverage and test counts are proxies; they do not show that routing or
> handoff works well.

The accepted coverage and test-count targets stay at their current levels (hold
the baseline). Later effort goes to measuring real outcomes, such as whether
account picks are right.

## When to use

Before starting work (which goal does it move?) and before calling it done
(did any number get worse?).

## Goals

Baselines were measured on 2026-12-29 at commit `6e37fe5`, linux/amd64,
go1.27.3, with an isolated HOME. M1 to M6 refer to the commands under
[Measure](#measure). "Hold" means no lower than the baseline.

| Area | Metric | Command | Baseline | Target |
| --- | --- | --- | --- | --- |
| Overall: build | `make ci` and `make darwin` succeed | `make ci && make darwin` | both pass | keep passing |
| Overall: tests | Passing tests incl. subtests | M1 | 691 | hold, 0 failures |
| Overall: coverage | Statement coverage of `internal/` | M2 | 89.9% | TBD |
| Overall: races | Test packages passing with `-race` | M6 | 16 of 16 | all |
| Routing and picker | Coverage of picker, classifier, `pick` | M3 `routing` | 89.4% | hold |
| Usage and limits | Coverage of usage, limits, status | M3 `usage-limits` | 92.1% | hold |
| Handoff and cooldown | Coverage of handoff, state, cooldown | M3 `handoff-cooldown` | 89.7% | hold |
| Headless, ACP, MCP | Coverage of headless, `acp`, `mcp` | M3 `headless-acp-mcp` | 86.8% | hold |
| Council and critic | Coverage of council, critic | M3 `council-critic` | 88.6% | hold |
| Jobs, Rex, webhooks | Coverage of jobs, rex, webhook, request IDs | M3 `jobs-rex` | 87.5% | hold |
| Output and CLI contract | Top-level report contract tests passing | M4 | 4 | all pass; change output only on purpose |
| Output and CLI contract | Top-level commands in `schema --json` | M5 | 26 | TBD (growth is a cost to justify) |
| Output and CLI contract | MCP handshake offline | M5 | `ok: true`, 7 tools | stays ok |

`internal/cmd/cmd.go` (shared routing and dispatch) and `config` count only in
the total.

## Outcomes not measured yet

These are what "working" means. All need real accounts, real state or a new
script, so none has a number.

| Area | Outcome metric | How it could be measured | Baseline | Target |
| --- | --- | --- | --- | --- |
| Routing | Share of labelled picks that were right | `sb tune` over the real decision log (Paul runs it; needs `sb feedback` labels) | TBD | TBD |
| Usage and limits | Share of accounts returning a non-null quota | `sb usage --json` on real accounts | TBD | TBD |
| Usage and limits | Real limit messages detected | replay sanitized CLI messages against `internal/limits` | TBD | TBD |
| Handoff | Limit-hit `sb exec` jobs finished on another account | needs outcome tracking that does not exist | TBD | TBD |
| Headless, ACP | Success rate against real CLIs and ACP clients | manual smoke test | TBD | TBD |
| Council, critic | Changes in result caused by the second model | needs a fixed task set | TBD | TBD |
| Overall | `sb status` time, cold and cached | timing on real accounts | TBD | TBD |

## Measure

Run from the repo root. The subshell uses a throwaway HOME so tests and `sb`
cannot write to real state. Do not point these at real accounts.

```sh
(
T=$(mktemp -d)
export GOPATH="$(go env GOPATH)" GOMODCACHE="$(go env GOMODCACHE)" GOCACHE="$(go env GOCACHE)"
export HOME="$T" XDG_CONFIG_HOME="$T/config" XDG_DATA_HOME="$T/data" XDG_STATE_HOME="$T/state"
unset SB_ACCOUNT SB_ACTIVE_ACCOUNT SB_CONFIG

# M1: passing tests, including subtests
go test -count=1 -json ./... | grep -c '"Action":"pass",.*"Test":'
# M2: statement coverage, total
go test -count=1 -coverpkg=./internal/... -coverprofile="$T/c.out" ./... >/dev/null
go tool cover -func="$T/c.out" | tail -1
# M3: statement coverage per subsystem
cov() { awk -v re="$2" -v name="$1" 'NR>1 { split($1,a,":"); if (a[1] ~ re) { n[$1]=$2; if ($3>0) h[$1]=1 } }
  END { for (k in n) { t+=n[k]; if (h[k]) c+=n[k] } printf "%s %.1f%% (%d/%d)\n", name, 100*c/t, c, t }' "$T/c.out"; }
cov routing 'internal/(picker|classifier)/|internal/cmd/pick\.go'
cov usage-limits 'internal/(usage|limits)/|internal/cmd/(usagecmd|status|statuscache)\.go'
cov handoff-cooldown 'internal/(handoff|state)/|internal/cmd/(handoff|cooldown)\.go'
cov headless-acp-mcp 'internal/provider/headless\.go|internal/cmd/(headless|acp|mcp)\.go'
cov council-critic 'internal/(council|critic)/|internal/cmd/(council|critic)\.go'
cov jobs-rex 'internal/(jobs|rex|webhook)/|internal/cmd/(jobs|rex|request)\.go'
# M4: report contract tests (top level)
go test -count=1 -v -run '^TestReport' ./internal/cmd | grep -c '^--- PASS'
# M5: CLI surface and MCP handshake, offline
go build -o "$T/sb" ./cmd/sb
"$T/sb" schema --json | python3 -I -c 'import json,sys; print(len(json.load(sys.stdin)["commands"]["children"]), "top-level commands")'
"$T/sb" mcp check --json
# M6: race detector (needs cgo)
go test -count=1 -race ./... 2>&1 | grep -c '^ok'
rm -rf "$T"
)
```

M1 and M6 only count passes. A lower number can mean a failure, so check
`make ci` too. M3 can differ by a statement between runs (`usage-limits` did), so
treat a change under 0.1 points as noise.

## How to change

Paul sets targets. When you update a baseline, rerun its command and record the
date and commit. Never enter an estimate; write TBD.
