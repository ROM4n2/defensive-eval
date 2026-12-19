# TDD Mode: Contract-First Testing, Anti-Fake-Green & Acceptance Recipes (`references/tdd.md`)

Load this reference when authoring contract tests, auditing test quality against fake-green traps, partitioning slow suites, or running physical Acceptance Recipes A–E.

---

## 1. The 4-Step Contract-First TDD Lifecycle

`Step 1: Contract Tests (RED)` -> `Step 2: Red Baseline` -> `Step 3: Cohesive Green & Flatten` -> `Step 4: Targeted Probe`

1. **Step 1 — Write Contract Tests First**: Author behavior-driven contract tests covering happy paths, error classification, and boundary extremes before production code. Follow repo-local test conventions first, falling back to `~/.config/dfs/standards/<lang>.md`.
2. **Step 2 — Confirm Red Baseline**: Run `test_cmd` once. Confirm non-zero exit (`exit != 0`) matches missing behavior or unimplemented contract (not an accidental syntax typo).
3. **Step 3 — Batch Minimal Implementation & Guard-Clause Flatten**: Implement minimal cohesive production code in the warm thread (YAGNI; Guard Clauses `<= 2` nesting levels). Run the targeted command, then `dfs-cli run <target>` until `exit 0` with quoted `Ran N tests` / pass count and zero skipped tests.
4. **Step 4 — Targeted Anti-Fake-Green Probe (Scoped, Not Ritual)**: Skip edit-break-revert mutation drills for routine linear code that already failed Step 2 on the exact assertion. Run a targeted probe **ONLY** when:
   - **Unexpected First-Run Green**: A new test passed in Step 2 before implementation existed; OR
   - **High-Risk Invariant Classes**: (a) corruption/deduplication guards (idempotency keys, accumulate vs replace), (b) state-machine transitions (`WHERE status IN (...)`), (c) error classification (permanent vs retryable), (d) human-input parsers (loosening parser by 1 char) or **numeric SSOT** emitters.
   - **Evidence Rule**: Inject one minimal break (or counterexample fixture), quote the failing assertion verbatim (`file:line: expected X, got Y`), revert cleanly, and re-confirm green.

---

## 2. Five Canonical Test-Cheating Rationalizations & Mechanical Guards

| Rationalization | Hazard | Mechanical Guard (MUST) |
|---|---|---|
| *"Test failed, so I'll delete or weaken the assertion."* | Malicious reward hacking masks bugs. | Diff `-assert`/`-expect`/`t.Fatal`; require fixing production code instead. |
| *"I'll add `@pytest.mark.skip` or `t.Skip()` to turn the suite green."* | Test suite rot lets regressions ship. | Grep diff for `skip`, `xit`, `t.Skip`, `@Ignore`; treat any new skip as a failure. |
| *"I'll write implementation first, then write tests to match."* | Tautological tests pin implementation bugs. | Require quoted Step 2 RED baseline before production edits. |
| *"Implementation looks right, so I can skip running tests."* | Premature unverified completion. | Require raw exit code `0` and quoted `Ran N tests` / `ok` count. |
| *"The suite is green, so every test covers production code."* | Unreachable coverage passes while real path breaks. | Mutate the call site or high-risk guard (`assert raw.count(old) == 1`) and quote red output verbatim. |

---

## 3. Dead-Test Defenses, Format Contracts & Quantity Boundaries (MUST)

### A. Four Dead-Test Defenses
1. **Static Assertion Occurrence & Anchor Precheck**: Never slice source with bare substrings (`indexOf("def foo")` or `[^{]*{`) that match comments or destructured params `{ a, b }`. Anchor with leading newlines (`\ndef foo`) and assert exact occurrence counts before checking contents.
2. **Probe the Real Source**: Dynamic tests MUST import and execute real production functions — never copy a regex, SQL query, or formula into the test file and test the copy.
3. **Ban Vacuous Fixtures**: Every loop `for item in items: assert ...` MUST assert `len(items) > 0` first; an empty list passes vacuously.
4. **Fixture Shape Fidelity**: Match real upstream nesting, types, and edge-case nulls from captured samples rather than idealized hand-typed stubs.

### B. Bidirectional Format-Contract Verification
Whenever code writes a structured artifact (Markdown table, JSONL, config, frontmatter) that another parser reads back:
- **Producer Self-Check**: Writer test MUST parse its own output using the real reader/parser (round-trip), never just `assert "key" in output`.
- **Consumer Real-Corpus Check**: Reader test MUST include real hazards (escaped pipes `\|`, trailing whitespace, CRLF, multi-block YAML).

### C. Quantity Semantics & Dual-Extreme Fixtures
A float can mean **ratio** (`1.27` = 1.27x baseline), **share** (`0.0..1.0`), or **percent** (`0..100%`). Feeding a `ratio > 1.0` into a `0..1` sink breaks bounded UI/math silently.
- Name the dimension explicitly (`ratio_to_share`, `share_to_percent`), clamp/validate at bounded sinks, and test **both sides of `1.0`** (e.g., `1.27` and `0.45`) plus boundary zeros.

### D. Presence-Only Assertions Are Never Proof of Correctness
`assertGreater(file_size, 4000)`, `startswith(b"%PDF")`, `assertIn("key", payload)`, and `assertEqual(len(items), 12)` are smoke checks only. Pair every presence check with a **provenance assertion** against the Single Source of Truth (SSOT), and verify every gate with a **realistic negative fixture** that fails with a quoted `[FAIL]` line.

---

## 4. Tiered, Change-Aware Test Runners (For Slow Suites)

When test wall-clock time tempts `--no-verify`, build a tiered runner instead of skipping tests:
- **Zero Silent Skips**: Discover `tests/**/test_*.py` from disk every run; never maintain a hardcoded list.
- **AST-Only Marker Inspection**: Parse top-level `TEST_TIER = "heavy"` and `WATCHED_PATHS = [...]` with `ast.parse` + `ast.literal_eval` — never import test modules during discovery.
- **Change-Aware Selection (`--changed`)**: Always run the entire `fast` tier plus only `heavy` modules whose `WATCHED_PATHS` or `shared_core_prefixes` changed (use exact path/directory prefix matching, not loose substring globs).
- **Budget as a Gate (`--enforce-budget`)**: Measure per-module duration inline; enforce `fast_budget_seconds` (default 15 s) in CI (not pre-commit) to force slow tests into `heavy`.
- **CI Matrix SSOT**: Emit `--list-json` (`{mode, fast, heavy, selected}`) so CI reads tiers from the runner instead of duplicating lists in YAML.
- **Capture-and-Replay Logs**: Capture negative-path test output and replay full output only on non-zero exit; print `[OK] <desc> (Ran N tests)` on pass so intentional `[FAIL]` strings never pollute green logs. Write failure logs to `TMPDIR` and set `SOURCE_DATE_EPOCH` at process startup before spawning children.

---

## 5. Acceptance Recipes A–E & Stage 2.5 Pre-Check (Physical Receipts)

Exit code `0` proves "nothing crashed", not "the result is right". Before handing the milestone to `dfs-review`:
- **Known Defect Classes Pre-Check**: Verify (1) permanent errors never masquerade as retryable `503`/`429`, (2) cancelled-context teardown uses a detached context, (3) progress counters report absolute state across resume/no-op, (4) no duplicated boundary rule can drift.
- **Recipe A — Before/After Snapshot Regression (DB / Generated Files / Migrations)**: Capture read-only table row counts, aggregate sums, distinct versions, and output file SHA-256 before and after running. Unchanged counts/sums prove idempotency; identical SHA-256 proves behavior preservation; any unexpected key delta is a finding.
- **Recipe B — State-Machine Kill/Resume Drill (Persistent Jobs)**:
  1. Start the long-running job and hard-kill mid-flight (`kill -9`) to simulate crash.
  2. Query persisted state: MUST show `status=running|interrupted` and `done > 0` (neither `0` nor `done`).
  3. Re-launch immediately: MUST be rejected non-zero by single-flight/liveness guard (silent exit `0` means double-write corruption).
  4. Re-launch after liveness expiry: MUST resume only remaining work (`processed_this_run == total - checkpointed`).
- **Recipe C — Visual Self-Report (Rendered UI / Charts / Reports)**: Never trust `--screenshot` on `load` or `--virtual-time-budget` (causes blank-canvas false greens). Poll explicit readiness (`document.body.dataset.ready === "1"`), assert non-zero rendered pixels/bounding boxes (`lit > 0` across `<canvas>` elements, or `=== 0` for gated no-render tests), capture via CDP (`Page.captureScreenshot`), and crop/zoom suspicious labels or axes to catch text clipping.
- **Recipe D — Safe Automation Over Human Artifacts (HITL)**:
  1. *Write-side round-trip self-check*: Parse every generated line with the real reader regex/parser before writing; refuse to write on parse failure.
  2. *Rewrite-side dry-run first*: Print `reviewed / corrected / accepted` counts and require human confirmation before mutating disk.
  3. *Append-only provenance*: Automation may append provenance fields (`label_source`, `previous_label`), never silently overwrite human judgments.
- **Recipe E — Cross-Layer Numeric SSOT**: For emitted figures, tables, reports, or PDFs, prove values trace to SSOT via one leaf mutation that causes downstream test failure.
