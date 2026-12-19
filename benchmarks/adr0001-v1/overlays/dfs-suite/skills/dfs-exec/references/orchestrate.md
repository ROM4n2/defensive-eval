# Orchestrate Mode: Escalation-Only Parallel Dispatch & Merge (`references/orchestrate.md`)

Load this reference **ONLY** when triggered by one of these hard boundaries:
1. The same milestone failed after **2** distinct fix attempts, or `dfs-cli check --mode stop` printed its consecutive-block stop directive — stop brute-forcing in the warm main thread and isolate recovery with a fresh-context worker.
2. Work genuinely splits across **`>= 2` disjoint file subtrees** that benefit from concurrent isolated builders.

> **Do NOT use** for sequential single-stream features (keep those in the warm `dfs-exec` loop to preserve prefix cache).
> **Self-Report Invariant (MUST)**: A child worker's report is a self-report, never proof — reproduce affected tests serially in the parent tree before merging.

---

## 1. Dual-Layer Dispatch Routing & Context Sizing

| Task Shape | Execution Surface | Why |
|---|---|---|
| Single-turn research, config check, or `<= 3` file reads | **In-thread (Orchestrator)** | Zero cold-start overhead; immediate synthesis. |
| Independent parallel audits or isolated single-milestone recovery | **Fresh Subagent (`delegate_task` / `invoke_subagent`)** | Clean ephemeral context prevents context-rot spin loops. |
| Multi-step repo coding across disjoint subtrees | **Isolated Worktree Worker** | Exclusive file ownership + branch isolation. |

- **Never Resurrect a Bloated Worker for a Small Follow-Up (MUST)**: Never resume a 50K-token worker just to patch a 5-line review finding (risks timeout and degraded accuracy). Dispatch a fresh small-context worker carrying only the exact `file:line` delta and failing receipt.
- **Single-Winner Lock & Cooperative Cancellation**: When racing or exploring in parallel, enforce a single-winner settlement lock and cancel losing subprocesses/RPCs cleanly so zero orphan processes linger.

### Runtime-Neutral Subagent Dispatch Contract
1. **Runtime-neutral first**: `delegate_task` carrying goal, exclusive file ownership, and explicit instructions.
2. **Claude Code / typed-agent fallback**: `invoke_subagent` with `subagent_type` only if the target agent exists; if absent, fall back to `delegate_task` / generic `self` worker (never silently pass an unresolvable `subagent_type`).
3. **Read-Scope Disclosure**: State the target scope upfront; require workers to list any files read outside their owned files with a one-line reason, and forbid edits outside that ownership.

---

## 2. The 6-Step Escalation & Parallel Loop

1. **Partition by FILE Before Dispatch**: Assign **exclusive write ownership per file** (publish owned vs forbidden table). Serialize any streams touching a shared file. Re-check ownership immediately if scope expands.
2. **Construct Lean Briefs**: Use [templates/tdd-builder-prompt.md](../templates/tdd-builder-prompt.md). Cite the repo invariants anchor by path (never paste global rules); pass only task delta + blast-radius test list.
3. **Serialize Shared Resources**: Run **one test process at a time** against shared DBs, sockets, caches, or working dirs to eliminate contention and false greens.
4. **Verify Serially in Parent Tree Before Merge**: Re-run blast-radius tests serially in the parent checkout and run `dfs-cli run <target>` (`exit 0`). For Track-3 or escalated builders, physically re-verify at least one claimed mutation failure verbatim before merge.
5. **Terminal Adversarial Evaluation**: Dispatch **1** read-only Evaluator via `dfs-review` (`dfs-review/templates/code-reviewer-prompt.md`) against the merged tree; the parent records the verdict and re-runs `dfs-cli run` on that exact `HEAD`. These are worktree integration checks, not authorization to merge a PR; repository CI or an independent Verifier provides acceptance.
6. **Merge by Branch Ref & Clean Worktrees**: Cherry-pick via registered branch ref (not raw SHA), verify serial tests, delete child branch, and prune exact worktree ID.

---

## 3. Deep Brief Construction Rules (8 Load-Bearing Practices)

1. **Blast-Radius Gate List**: When changing a signature, return shape, transport, or shared fixture, grep the *entire* test tree for every caller and mock and add all matching test files to builder, reviewer, and orchestrator gate lists.
2. **Frozen Surface Rule on Relocations**: When moving stabilized contracts, instruct the worker to change zero assertion text, report suspected defects instead of editing them, and prove Triple Conservation (`Delta == 0`).
3. **Residual Inventory Handback**: After batch 1 of a multi-batch split, line numbers drift. Require each worker to return an empirical inventory of remaining headers/symbols/counts; instruct batch 2 to locate by **symbol/content**, never stale line numbers.
4. **Hoist Forced Copies Before Batch 2**: If file-ownership isolation forced a temporary helper/fixture copy in batch 1, hoist it into the shared layer before dispatching batch 2 (confirming framework hooks such as `autouse` still bind).
5. **Re-Verify Prior Fixes Survived Restructuring**: After splits/moves, grep the parent tree for earlier batches' fixes to confirm none were dropped.
6. **Phrase Premise-Dependent Instructions as Intent**: When instructing "do X because Y holds", tell the worker to verify Y in code first and report contradictions rather than blindly obeying X.
7. **Mandate Base Branch Reset First**: Worktrees often spawn from default-branch HEAD (`main`/`master`). Mandate `git checkout <target-branch>` (or merge/rebase check) as the worker's very first command before reading or editing.
8. **Bracket Hygiene & Boundary Sensing**: Use square-bracket section markers (`[AGENT_STATUS]`, `[Diff Content]`) rather than angle brackets (`<tag>`) that dispatchers reject as unexpanded templates. Instruct workers to report (never edit) contradictory comments or dead call sites spotted outside their owned files.

---

## 4. Field Pitfalls Catalog (Worktrees, Windows Locks & Contention)

- **Parent Workspace Misrouting (`GOWORK=off`)**: Inside `.worktrees/subagent-<id>`, a parent `go.work`, `pnpm-workspace.yaml`, or Cargo workspace can silently compile/test the *parent* tree. Mandate `GOWORK=off` (or equivalent isolated-root flag) on every worker command.
- **Worktree Base Commit Drift**: Always inspect `git log -n 1` on the child branch before merging to verify it descended from the feature branch rather than stale `main`.
- **Cherry-Pick by Branch Ref, Not Raw SHA**: Raw SHAs can fail with `fatal: bad object` across unflushed worktrees. Always run `git cherry-pick <child-branch-ref>`, verify tests, then `git branch -D <child-branch-ref>`.
- **Windows File-Lock Salvage Sequence**: Indexers or Python processes on Windows often lock `.worktrees/subagent-<id>`, causing `rm -rf` to fail with `Permission denied`. Run `git worktree prune`; once `git worktree list` shows only the parent checkout, Git state is clean — do not halt the pipeline.
- **Inner-First Exact-ID Cleanup**: Parallel dispatches can nest worktrees (`.worktrees/A/.worktrees/B`). Remove inner before outer and prune by exact `<subagent-id>` — **never** run `rm -rf .worktrees/*` while siblings run. Deduplicate `.worktrees/` in `.gitignore` before committing.
- **No Empty Turn on Dispatch or Re-Entry**: Emit a one-line status on dispatch, and execute the full closing cascade (`cherry-pick -> serial test -> dfs-cli run -> worktree prune -> next step`) in one turn after Reviewer `PASS`.
- **Write-Warning Invalidation**: If the runtime logged any failed file write during a worker run, treat all numbers reported from that file as invalid and re-derive them in the parent tree. Reproduce unreproduced child findings before logging backlog items.
