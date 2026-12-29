---
name: empirical-research
description: Use when a new ask, feature idea or "would it be better if" question about Switchboard (sb) needs a tested answer before any product code changes.
---

# Empirical research

> **Approved by Paul on 29 Dec 2026.**

Research does not change product code. Product changes start only after the
verdict is accepted.

## When to use

For new asks, new ideas and claims about how a provider CLI behaves. Skip it
for a plain bug fix with a failing test.

## Procedure

1. **Restate** the ask in one or two sentences, including what would be
   different for the user.
2. **Check** it against:
   - [design-principles](../design-principles/SKILL.md), by number
   - [project-goals](../project-goals/SKILL.md), which metric should move
   - the sb guide (`skills/sb/SKILL.md` from the repo root), `SPEC.md` and
     `git log`, in case it exists or was already decided
3. **Hypothesis:** "If we do X, then Y changes, measured by Z." Say what result
   would prove it wrong.
4. **Design the smallest experiment:** a test, benchmark, `--dry-run`, or a
   prototype in a scratch worktree or temp copy outside this checkout.
5. **Run it.** Follow the safety rules in `AGENTS.md`. Use fake CLIs and the
   isolated HOME from project-goals. If the answer needs real accounts or
   quota, stop and ask Paul.
6. **Collect evidence:** the exact commands and the relevant output, with no
   secrets or user-specific paths. Include results that cut against the idea.
7. **Write the verdict** and give it to Paul: adopt, reject, or needs Paul's
   decision.

A claim you could not test is "not verified", not true. Choose "needs Paul's
decision" when principles conflict, the evidence is incomplete, or the idea
changes a contract in `SPEC.md`.

## Verdict template

```markdown
## Verdict: <adopt | reject | needs Paul's decision>

**Ask:** <restated>
**Hypothesis:** <if X then Y, measured by Z>
**Experiment:** <what was built or run, and where>
**Evidence:**
- `<command>` -> <result>
**Not tested:** <what remains unknown>
**Principles:** <numbers supported or broken>
**Goals:** <metric, before -> after, or TBD>
**Recommendation:** <one next step, or the question for Paul>
```

If Paul overrides the recommendation, record the reason as a candidate in
design-principles.
