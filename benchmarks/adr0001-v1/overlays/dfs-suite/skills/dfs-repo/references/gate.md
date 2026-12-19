# Gate Mode: 0-Token Mechanical Gate Design & Verification (`references/gate.md`)

Load this reference when `dfs-repo` is turning a recurring defect class into a deterministic pre-commit, pre-push, or CI mechanical gate.

> **Invariant (MUST)**: A rule that lives only in prose does not exist. A rule on an executed path (hook, CI job, linter) exists — and only when proven to fire on a real defect.

---

## 1. The 4-Step Gate Design Procedure

`Step 1: Preconditions` -> `Step 2: Exit Contract` -> `Step 3: Three Proofs` -> `Step 4: Anti-Dilution`

### Step 1: Preconditions
1. Name the failure shape in **one sentence** citing concrete incidents.
2. Choose enforcement layer deliberately: pre-commit for fast single-digit-second author feedback; CI for authoritative unbypassable backstop.
3. Wire it into the existing gate surface instead of inventing a parallel one: `dfs-cli check --only hygiene|structure` for repo-wide rules, or a repo-local script invoked from the same hook/CI entrypoint.

### Step 2: Binary Exit Contract & Prescriptive Output (MUST)
- `0` = clean pass | `1` = violation found **or** the gate could not run (bad config, missing dir, `0` scanned targets, environment error).
- **Never fail open**: a malformed config falling back to defaults turns "broken gate" into "clean repo". Unrunnable is a block, not a pass.
- **Prescriptive Output (MUST)**: Every failure prints exactly two lines — `[BLOCK] <cause> at file:line` and `[NEXT] <exact remediation command>`. Silent failures and bare `rc != 0` are not acceptable gate output.

### Step 3: Three Mandatory Proofs (Record in PR / Commit Receipt)
1. **Proof 1 — Liveness**: Execution log proves non-zero scanned targets on the actual trigger (`Scanned N files`; `0` scanned targets MUST exit `1` with `[BLOCK]`).
2. **Proof 2 — Discriminative Mutation**: Inject one realistic defect (asserting `raw.count(old) == 1` so drifted anchors never silently replace zero times), run through the **outermost entrypoint** (hook / CI target / CLI default), confirm `exit 1` with `[BLOCK]` + `[NEXT]` quoting the gate's exact tag + `file:line`, revert, confirm `exit 0`.
3. **Proof 3 — Cost Budget**: Measure wall-clock duration; pre-commit gates MUST finish in single-digit seconds (heavy whole-repository scans belong in CI to avoid `--no-verify`).

### Step 4: Adjudicating an Anti-Dilution Stop
When an initial scan returns a high hit count, NEVER bulk-suppress first:
1. **Bifurcate** every hit into genuine incident vs legitimate site (*if this fails, does the caller still receive a success-shaped result?*).
2. **Narrow only by mechanism** (never hit count), document the excluded class in the gate header, and re-run the mutation proof.
3. **Fix genuine incidents** (even ones narrowed out of scope); delete obsolete exemptions in the same commit.
4. **Report exact arithmetic**: `original = narrowed N + fixed M + suppressed K`.
5. **Lock the motivating incident**: the refined criterion MUST still reject a unit fixture shaped like the original defect. Transitional suppressions require an owner and tracked backlog issue.

---

## 2. Four Dead-Gate Traps & Fire-Ability Checklist (MUST)

1. **Normalization Trap**: A gate reading bytes an upstream stage already normalized can never fire (e.g., `git show :path` after `git add` under `text eol=lf` strips CRLF; parsed YAML collapses duplicate keys). Gate the **declaration** (`.gitattributes` / `.git/info/attributes` pin) plus the narrow case where raw worktree bytes execute (`.githooks/*`).
2. **Unreachable Wiring Trap**: Unit-testing `check_x.py` directly leaves the hook/CI call site untested. Ship at least one test triggering the defect through the outermost entrypoint and asserting the gate's own tag (not just `rc != 0`).
3. **Self-Rejection Trap**: A gate MUST pass on the output of its own installer (`dfs-cli install` -> gate returns `exit 0`).
4. **Exit-Code & Wrapper Collapse Trap**: A shell/CI wrapper ending with `echo "done"` overwrites `$?` with `0`. Always capture `rc=$?` and `exit "$rc"`. Trust the raw log body (`Ran N tests`, `PYEXIT=`) over a wrapper exit code.
5. **Mechanism Over Regex**:
   - Use runtime authority introspection (`AST`, `__all__`, ESM dynamic import) instead of line-anchored regexes (`^export` misses `export { a as b }`, indented exports, and `export *`).
   - Strip comments with a tokenizer state machine (never naive regex that breaks on JS regex literals or URL strings).
   - Never use `--virtual-time-budget` for headless visual gates; require explicit `dataset.ready === "1"` and non-zero rendered pixels/bounding boxes.
   - Verify security linter config keys against schema so misspelled keys cannot fail open (`exit 0`).

### Pre-Ship Fire-Ability Checklist
- [ ] Mutation injected with `assert raw.count(old) == 1` -> `exit 1` with `[BLOCK]` + `[NEXT]`, `file:line`, and tag -> reverted -> `exit 0`.
- [ ] Triggered through outermost hook/CI/CLI entrypoint asserting exact tag.
- [ ] Installer self-acceptance test exits `0`.
- [ ] Normalization stage audited (defect can still exist in inspected representation).
- [ ] Un-runnable/malformed config tested for `exit 1` (never a silent pass).
- [ ] Launching wrapper preserves and exits with `$?`.

---

## 3. Adversarial Evasion Pass & Differential Gate Proof

For any new matcher-based gate (regex, token predicate, import boundary), run a cold read-only evasion pass on scratch copies probing: renamed/aliased symbols, orthographic variants (quotes, multiline, concatenation), unparsable computed values (MUST fail closed as `unverifiable-<thing>`), unusual import/export forms (`export { a as b }`, indented, `export *`), lexical traps (`/*` inside regex, `//` in URLs), and negative controls (legitimate code stays green). Convert every confirmed evasion into a parametrized regression test asserting the named criterion.

**When refactoring an existing gate's internals**: prove behavior preservation via a **differential run** comparing parent vs new gate on one identical fixture tree covering all pre-existing registry members across widened shapes, requiring order-identical `(path, line, rule)` triples (excluding newly added members).
