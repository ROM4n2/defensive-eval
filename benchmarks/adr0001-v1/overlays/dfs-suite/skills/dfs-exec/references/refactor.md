# Refactor Mode: Behavior-Preserving Simplification & Seam Safety (`references/refactor.md`)

Load this reference when performing pure structural refactoring, complexity reduction, guard-clause flattening, module splitting, or test-monolith decomposition inside `dfs-exec`.

---

## 1. Behavior Preservation Invariant (MUST)

> Do NOT touch production code until the full test suite is verified GREEN with an exact passing count `N`. Stop immediately if the collected test set, test IDs, assertions, or pass count `N` change. Refactoring commits MUST contain zero feature additions or behavioral changes.

---

## 2. The 5-Step Refactoring Lifecycle

`Step 0: Baseline` -> `Step 1: Deletion` -> `Step 2: Flatten` -> `Step 3: Deepen` -> `Step 4: Verify & Commit`

### Step 0: Establish Green Baseline (MUST)
1. Run the full relevant test suite before editing and record exact passing count `N`.
2. If tests fail or do not exist, STOP — route to `dfs-debug` (broken baseline) or `references/tdd.md` (write contract tests first in a separate commit).
3. If splitting files or moving symbols across modules, execute the **Seam-First Split Protocol** (§3) first.

### Step 1: The Deletion Test — Remove Before Reshaping
Before reorganizing code, ask: **can this be deleted entirely?**
- Delete single-implementation interfaces/ABCs, speculative forwarding wrappers, unreachable dead code, and duplicated helpers.
- Re-run tests and confirm exact count `N` passes.

### Step 2: Flatten & Consolidate
Apply in order:
1. **Guard Clause Flattening**: Max **2 levels** of indentation. Return early on preconditions and invalid states so the happy path reads straight down.
2. **Ladder of Reuse**: Level 0 (YAGNI delete) -> Level 1 (Stdlib built-ins) -> Level 2 (Existing dependencies) -> Level 3 (Minimal custom code).
3. **Extract Cohesive Helpers**: Split functions `> 40` lines into focused single-purpose pure helpers. Confirm exact count `N` passes.

### Step 3: Deepen Modules
A deep module exposes a minimal public surface backed by high-cohesion internals:
- Narrow exported signatures; push caller sequencing and bookkeeping inward.
- When splitting large files, enforce package boundaries and **Test Triple Conservation** (§5).

### Step 4: Verify Green & Atomic Commit (MUST)
1. Re-run the full test suite and verify exact passing count `N` (revert atomic edit immediately if broken).
2. If symbols relocated across modules, run the **Post-Move Mock Reachability Guard** (§4).
3. Commit atomically per concern (`delete`, `flatten`, `stdlib`, `deepen`). Run `dfs-cli run` (and `dfs-review` at milestone/PR boundary when public contracts or module boundaries moved).

---

## 3. Seam-First Split Protocol (Modernize Probes Before Moving Code) (MUST)

When splitting a monolith or large file across modules, commit ordering is load-bearing:
1. **Audit Test Coupling**: Inspect all tests covering the target file. Identify tests pinning internal layout (text slicing with `indexOf`/regex, importing private helpers from the old path, asserting internal call counts).
2. **Commit 1 — Modernize to Public Contract Probes**: Rewrite internal-coupled assertions into behavioral probes against the public entrypoint while production code stays in its original file. Confirm modernized probes pass AND fail under a deliberate production mutation.
3. **Commit 2 — Relocate Production Code**: Move code only after location-independent probes are green. Never rewrite tests and relocate production code in the same commit.

---

## 4. Post-Move Monkeypatch / Mock Reachability Guard (MUST)

Moving `helper` from module `A` to module `B` while re-exporting `from B import helper` in `A` silently breaks tests patching `A.helper` when callers inside `B` now invoke `B.helper` directly — the suite can stay 100% green while hitting the real dependency.
- After any cross-module move, grep all `patch(` / `monkeypatch.setattr(` targets for moved symbols.
- Update patch targets to the **module where the symbol is looked up at call time** (`B.helper`).
- Run **one mutation probe** (force `B.helper` to raise or return a sentinel) to prove interception is live.

---

## 5. Test-Monolith Split Triple Conservation (MUST)

When splitting a large test file into focused modules by surface:
1. Capture pre-split baseline: (a) total collected test items (`pytest --collect-only -q` / `go test -list .`), (b) normalized set of test node IDs (without file prefix), (c) total `assert` / assertion helper count.
2. Enforce **Triple Conservation (`Delta == 0`)**: After splitting and removing the monolith, the union of new test files MUST preserve **100% of test functions, 100% of parameterized test IDs, and 100% of assertions**.

---

## 6. Output Schema: Quantitative Delta Report

Every pure refactoring deliverable MUST end with this summary:

```markdown
# Code Refactoring Summary: [Target Module]

- **Max Indentation Depth**: `4 levels` -> `2 levels` (Guard Clauses)
- **Lines of Code (LOC)**: `340` -> `195` (-42.6%)
- **Deletions**: <what was removed and why>
- **Stdlib / Existing Reuse**: <custom X -> stdlib Y>
- **Seam & Conservation Proof** (if splitting): <test count N -> N, IDs/asserts conserved, mock reachability verified>
- **Test Integrity**: PASS — all N tests passing (Green-to-Green preserved)
```

---

## 7. Refactor-Specific Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"There are no tests, but I'll refactor carefully."* | Undetected regressions in untested code. | Require green baseline `N` first; write contract tests in a separate prior commit. |
| *"A test failed after flattening, so I updated the assertion."* | Silent regression disguised as cleanup. | NEVER modify test assertions during pure refactoring. |
| *"I'll batch cleanups across 10 files into one mega-commit."* | Unreviewable diff; impossible to bisect rollback. | Commit atomically per concern (`delete`, `flatten`, `stdlib`, `deepen`). |
