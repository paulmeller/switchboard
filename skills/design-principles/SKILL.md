---
name: design-principles
description: Use when making or reviewing a Switchboard (sb) design decision, such as choosing between two approaches, adding a flag, source or adapter, or changing what sb reads, writes, launches or prints.
---

# Switchboard design principles

> **DRAFT for Paul to edit.** Starter principles inferred from the code, docs
> and merged PRs. None is confirmed until Paul says so.

## When to use

Before choosing between two approaches, and when reviewing a change that alters
behaviour. `SPEC.md` is the contract. If a principle disagrees with it, follow
`SPEC.md` and tell Paul.

## Principles

1. **Launch the genuine CLI; never become a proxy or credential store.**
   Why: each provider's tool keeps control of sign-in and traffic.
   Shown in: `SPEC.md` (Purpose and boundaries), `internal/provider/provider.go`,
   `internal/provider/headless.go`.
2. **Unknown stays unknown: report null, never estimate, and login is not credit.**
   Why: a guessed quota sends work to the wrong account.
   Shown in: `internal/usage/usage.go`, `internal/cmd/status.go` (PR #27).
3. **Reporting and previews spend no quota and launch no task.**
   Why: looking must be safe to repeat. Known writes: usage caches and history,
   and the decision log on dry runs.
   Shown in: `internal/usage/claude.go`, `internal/usage/live.go`,
   `internal/cmd/lastgood_test.go`, `SPEC.md` (read-only usage reporting).
4. **Anything riskier or costlier needs opt-in, and a pin is never swapped.**
   Why: approval bypass, metered spend and account hopping are the owner's call.
   Shown in: `internal/cmd/headless.go` (`--yes`, PR #30),
   `internal/picker/picker.go` (Codex primary, `codex_account_hop`, PR #15),
   `internal/cmd/stopat.go` (pinned account refused, PR #28).
5. **Do not relay or keep raw output or secrets beyond what the feature needs.**
   Why: CLI output can hold prompts and tokens. Status and usage emit only
   normalized values.
   Shown in: `internal/limits/limits.go` and `internal/provider/tail.go`
   (in-memory tail, PR #12), `internal/handoff/briefing.go` (never written to
   disk, PR #13).
   Exception to settle: `internal/cmd/request.go` stores child stdout and stderr
   for request-ID replay (PR #36).
6. **Scripts depend on `--json`, `--plain` and exit codes; human tables may change.**
   Why: agents call `sb`, so a silent contract change breaks them.
   Shown in: `internal/output/output.go`, `internal/cmd/report_golden_test.go`
   (PR #24).
7. **Refuse bad or unmet requests before any side effect.**
   Why: a wrong launch spends quota and can edit files.
   Shown in: `internal/config/config.go` (unknown keys rejected),
   `internal/cmd/request.go` (`--machine` fails closed, PR #36).
8. **Bound every wait, loop and buffer.**
   Why: unattended runs must end without someone watching.
   Shown in: `internal/critic/critic.go` (two rounds at most, PR #33),
   `internal/cmd/council.go` (per-member timeout, PR #34),
   `internal/config/config.go` (`max_handoffs` default 2, PR #13).

## How to use

1. Write the two (or more) options in a sentence each.
2. Mark which principles each option supports or breaks, by number.
3. Pick the option that breaks none. If every option breaks one, or two
   principles pull apart, stop and ask Paul.
4. Name the deciding principle in your summary or PR description. If none
   applied, say so.

Open tension: unknown usage does not block a launch, even with `--stop-at`
(it warns and proceeds). That favours availability over principle 7.

## Replay check

Past decisions with known answers. After editing the list, ask a fresh agent to
decide each from the principles alone (hide the last column).

| Question | What was decided |
| --- | --- |
| Hop to a second Codex account when the first hits a limit? | No unless opted in (PR #15) |
| Headless agy without `--yes`: its default print mode? | No, pass `--mode plan` (PR #30) |
| `--stop-at` with unknown usage: block the launch? | No, warn and proceed (PR #28) |
| Keep an implicit `claude/plain` account? | No, named profiles only (PR #18) |

## How to change

- Paul edits this list directly.
- When Paul overrides a decision, write the reason as a line under
  **Candidates**. Promote it only when Paul agrees.
- Propose removing a principle that has not changed an outcome.

### Candidates

None yet.
