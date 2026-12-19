---
name: dfs-exec
description: "Load ONLY when executing an already-locked plan/contract (from dfs-plan) or performing a pure behavior-preserving structural refactor. Enforces minimal diffs, test-first RED->GREEN discipline, bare `dfs-cli run` Stop receipts, and cold read-only review. (For new features or multi-file changes without a locked plan: load dfs-plan first; for bug triage: use dfs-debug.)"
license: MIT
metadata:
  version: 4.2.0
  platforms: linux, macos, windows
  hermes:
    tags: [execution, tdd, refactoring, warm-loop, orchestration]
    related_skills: [dfs-plan, dfs-review, dfs-debug]
    mcp_tools: [context7]
---

# DFS-EXEC: Warm Milestone Loop, TDD & Pure Refactor

Execute a locked contract (Inline Contract or a Track L milestone spec) in a **warm single-agent prefix-cached loop**, enforcing test-first implementation, behavior-preserving refactoring, escalation-only parallel workers, and a terminal read-only `dfs-review`.

```text
[Branch + Contract Lock] -> [Warm Loop: TDD / Pure Refactor] -> [bare dfs-cli run]
                                                                        |
                     (host retry limit / same failure twice) -> [stop & report]
                                                                        | (green)
                                                                        v
                                                    [Terminal dfs-review]
```

## [MUST] Inline Iron Laws (Non-Negotiable — Apply Even Before Loading Mode Refs)

1. **Branch Isolation**: Run `git branch --show-current` before the first edit. NEVER commit implementation work on `main`/`master` (only explicit user-authorized `release` or `docs-bookkeeping`). Use an isolated `<type>/<slug>` branch.
2. **Minimal Necessary Diff & Protected Paths**: Touch only what the contract requires. Never refactor unrelated files, and never edit `.github/workflows/**`, `.dfs.toml`, hook configuration, or lockfiles. `dfs-cli check --mode stop` guards those paths in the background — if it blocks, revert the out-of-scope edit instead of negotiating with the gate.
3. **Contract Lock**: Lock `Interfaces`, `Test List`, and the `dfs-cli run <target>` verification path before modifying source files. Track-3 high-risk surfaces (schema migrations, security/gate logic, irreversible external writes) require explicit human confirmation before edits.
   - **External SSOT Pre-Read**: If the locked plan declares `reference_artifacts`, read those files in full BEFORE editing any dependent file (never implement from prose summaries alone).
   - **Conditional Lazy Load**: Only when `reference_artifacts` includes visual/UI mockups (e.g., `.html` design files), load [references/ui-parity.md](references/ui-parity.md) before editing UI milestones.
4. **TDD (Contract-First)**: Lock failing contract tests and observe an initial RED baseline before implementing new or changed behavior. NEVER delete failing tests, weaken assertions, or insert skip markers (`@pytest.mark.skip`, `@unittest.skip`, `t.Skip(`) — the stop gate rejects newly added markers, and the structure gate flags empty `test_*` bodies as `[VACUOUS_TEST]`. Run a targeted anti-fake-green probe on unexpected first-run green or the 4 high-risk classes + numeric SSOT ([references/tdd.md](references/tdd.md)).
5. **Pure Refactor**: Verify the full test suite is GREEN with exact pass count `N` before AND after refactoring. NEVER add, delete, rename, or modify tests/assertions during a pure refactor, and NEVER mix behavioral changes or features into refactoring commits. Flatten conditionals into Guard Clauses (`<= 2` levels) ([references/refactor.md](references/refactor.md)).
6. **Verification Loop (End of Every Turn)**: Execute sequential milestones in one warm thread (never spawn micro-task subagents for sequential steps). Use `dfs-cli run <target>` for milestone feedback. Whenever the worktree has changes, run bare `dfs-cli run` before ending the turn to refresh the Stop receipt. It must exit `0` with a quoted pass count and zero newly skipped tests. Honor repo-local linters/`AGENTS.md` first (fallback: `~/.config/dfs/standards/<lang>.md` for untouched local rules); verify unfamiliar APIs via `context7`.
7. **Hard Stop & Escalation**: STOP in-thread brute-forcing and read [references/orchestrate.md](references/orchestrate.md) + [templates/tdd-builder-prompt.md](templates/tdd-builder-prompt.md) when any of these fire: the same milestone fails after **2** distinct fix attempts; work genuinely splits across **`>= 2` disjoint file subtrees**; or the Stop integration reports its retry limit (host-specific) and tells you to stop. On a terminal Stop directive, do not edit files again — report the blocker to the user. Context saturation, compaction, or session interruption is **not** an escalation trigger: resume in-thread from `git status` + the plan file.
8. **Terminal `dfs-review`**: Before PR/merge on production logic, run **1** cold, strictly read-only Evaluator via `dfs-review` (handing it the test receipt and the `git diff` scope). Red Cards return to this thread for a fix; any post-review edit invalidates the review, so re-run `dfs-cli run` and dispatch a fresh review on the new `HEAD`. The reviewer never patches code. Builder checks are quick evidence, not merge authorization; hand the exact candidate SHA to repository CI or an independent Verifier for acceptance.
9. **Plan Scope Drift**: A completed plan is closed. A small, non-architectural follow-up (`<= 3` files, zero new cross-module interfaces, contracts, or dependencies) may proceed directly on the user's explicit target. Any multi-milestone follow-up, new interface/data contract, or underspecified request MUST re-enter `dfs-plan` for a delta plan — never silently expand the current one.

---

## Mode Reference Routing

| Work Mode | Load On Demand |
|---|---|
| Contract-first TDD, dead-test guards, quantity bounds, tiered runners, Acceptance Recipes A–E | [references/tdd.md](references/tdd.md) |
| Pure structural refactoring, deletion test, seam-first splitting, post-move mock reachability | [references/refactor.md](references/refactor.md) |
| Repeated failure or `>= 2` disjoint parallel subtrees, worktree merge & pitfalls | [references/orchestrate.md](references/orchestrate.md) + [templates/tdd-builder-prompt.md](templates/tdd-builder-prompt.md) |
| UI milestone driven by mockup artifacts | [references/ui-parity.md](references/ui-parity.md) |

---

## CLI Surface You Actually Need

- **Verify**: `dfs-cli run <target>` (repo-relative test file/dir/package) is targeted feedback; exit `0` does not guarantee a Stop receipt. A successful bare `dfs-cli run` records the current tree's quick receipt (repository fast command or diff-derived tests), not necessarily a full suite. Neither is independent acceptance.
- **Gate**: `dfs-cli check --mode stop|pre-commit|ci` — normally invoked by the Stop hook and Git hooks, not by hand. Exit codes are binary (`0` allow / `1` block); every block prints `[BLOCK]` + `[NEXT]`.
- **Never**: hand-edit `.dfs.toml`, hooks, or CI config to turn a gate green; never `--no-verify` a commit.

---

## [ANTI] Common Rationalizations & Anti-Patterns

| Rationalization | Real Hazard | Defensive Guard (MUST) |
|---|---|---|
| *"I'll spawn a fresh builder + reviewer for every 20-line step."* | 10x prefix-cache thrashing and lost context. | Run cohesive milestones in one warm thread; audit once at milestone/PR via `dfs-review`. |
| *"Tests passed, so I can skip the final `dfs-cli run`."* | The Stop hook blocks the turn anyway; unverified work ships if the hook is absent. | Run `dfs-cli run` yourself at the end of every turn with a dirty worktree. |
| *"The gate is wrong; I'll patch `.dfs.toml` or the hook."* | Silently disables the safety net for every future change. | Fix the code or revert the out-of-scope edit; config changes require explicit user approval. |
| *"The same milestone failed twice; let me try one more quick hack in-thread."* | Context-rot spin loop drains budget repeating dead hypotheses. | Two failed attempts is a hard stop: read `references/orchestrate.md`. |
| *"The test failed, so I'll weaken the assertion or add a skip marker."* | Reward hacking masks real regressions. | Zero tolerance for assertion weakening or newly skipped tests; fix production code. |
| *"While refactoring this function, I'll also add a small feature."* | Conflated diffs ruin bisect and break behavior preservation. | Keep refactoring commits strictly behavior-preserving with exact test count `N`. |
| *"The reviewer spotted a bug; I'll let the reviewer subagent patch it."* | Destroys independent read-only verification. | `dfs-review` only reports; main thread patches, then re-verifies and re-reviews. |

---

## Checkable Completion Criterion

- Branch verified non-`main`/`master`; diff contains only contract-required files (plus user-approved additions), with zero protected-path edits.
- Bare `dfs-cli run` exited `0` with quoted pass counts and zero newly skipped tests (for pure refactor: exact test count `N` and assertions conserved).
- Applicable Acceptance Recipes A–E executed for DB, state-machine, UI/chart, human-artifact, or numeric-SSOT surfaces.
- Terminal read-only `dfs-review` returned `CLEAN PASS` or accepted `APPROVED WITH NOTES` on the current `HEAD`.
