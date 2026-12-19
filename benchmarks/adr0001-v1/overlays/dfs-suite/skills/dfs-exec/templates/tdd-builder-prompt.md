# Escalated / Parallel TDD Builder Brief (`templates/tdd-builder-prompt.md`)

Use this brief **only when escalating**: the same milestone failed after **2** distinct fix attempts, `>= 2` genuinely disjoint file subtrees justify parallel workers, or the Stop gate issued its consecutive-block stop directive. Standard sequential milestones run in the warm `dfs-exec` main thread without spawning a builder subagent.

## Prompt Template

```python
delegate_task(
    goal=f"""You are an isolated TDD Builder for Milestone {milestone_id}: {milestone_name}.
Follow Contract-First TDD (dfs-exec/references/tdd.md) and enforce strict file ownership.

Base Branch Check (FIRST): `git checkout {branch}` (verify current branch matches target; prefix `GOWORK=off` for Go worktrees).
Exclusive Write Ownership: {target_files}
Verification Command: `dfs-cli run {verify_target}`
Protected paths (never edit): `.github/workflows/**`, `.dfs.toml`, hook config, lockfiles.

Instructions:
1. Read repo invariants anchor (`{repo_invariants_path}`) once; obey project red lines without restating them.
2. Lock contract tests first and observe initial RED failure before editing production code.
3. Implement minimal cohesive code strictly inside your owned files with Guard Clauses (`<= 2` nesting levels).
4. Run `dfs-cli run {verify_target}` serially until exit `0`. If it blocks, follow the printed `[BLOCK]` / `[NEXT]` lines; if it reports its consecutive-block limit, stop and report instead of editing again.
5. Run a targeted anti-fake-green probe ONLY if tests passed on first run without code OR logic touches the 4 high-risk classes (corruption/dedupe, state edges, error classification, human parsers) or numeric SSOT: quote failing assertion verbatim (`file:line: expected X, got Y`), revert, confirm green.
6. Mandatory report fields:
   - Quoted verification receipt + exact pass counts and the tree hash printed by `dfs-cli run`
   - Every file read outside your owned files with a one-line reason (ZERO edits outside ownership)
   - What you could NOT validate on this host (Residual Unknowns)
   - Any contradictions or defects spotted outside your owned files (report only; do NOT edit).

[AGENT_STATUS]
Milestone: {milestone_id} | Role: Escalated TDD Builder | Mode: Contract-First
Invariants Anchor: {repo_invariants_path}
[/AGENT_STATUS]
"""
)
```

## Runtime Neutrality & Syntax Safety
- **Runtime-neutral path**: `delegate_task(goal=...)`; fallback: `invoke_subagent` with `TypeName: "self"` (see `references/orchestrate.md` §1).
- **Bracket-tag safety**: Keep structural blocks in `[AGENT_STATUS] ... [/AGENT_STATUS]` (never angle-bracket `<tag>` wrappers, which dispatchers reject as unexpanded templates).
- **No gate flags to pass**: there is no milestone-gate command to hand over. The worker owns its own `dfs-cli run` loop; the parent re-verifies serially before merging.
