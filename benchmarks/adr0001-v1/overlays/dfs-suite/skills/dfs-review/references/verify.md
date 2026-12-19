# Verification Mode: Physical Proof, Zero-Cost Probes & Eval-Harness Gates (`references/verify.md`)

Load this reference when `dfs-review` must prove or refute `UNVERIFIED` / disputed findings, re-verify a registered backlog batch on the current baseline, audit a context anchor for drift, or triage counter-intuitive evaluation/benchmark results.

> **Read-Only Invariant (MUST)**: Verification NEVER repairs production code in the same pass. Throwaway probes MUST be deleted in the same command chain with clean `git status` confirmed.

---

## 1. The 9-Step Physical Claim Verification Procedure

Use whenever a review, static scan, or backlog row makes an unverified claim — and always **re-verify every row of a scheduled batch on the current baseline**, because prior patches silently close stale rows.

1. **Restate claim as a checkable predicate**: State the exact true/false condition before reading code; split compound claims.
2. **Trace the full hop and callers**: Cite `path:line` across config default -> helper -> call site -> entrypoint.
3. **Prove absence with negative search**: Back negative claims with an exact, re-runnable grep/regex command returning `0` hits.
4. **Prefer executed receipts over prose quotes**: Run the narrowest relevant test or zero-cost probe and explicitly state what it does NOT cover.
5. **Check the CONDITION of self-healing paths**: Verify the `if` guard triggers on subsequent/resumed runs, not only clean initial state.
6. **Separate verdict from severity**: Assign pure-English verdicts — `CONFIRMED` (holds), `REFUTED` (disproven/unreachable), `REGRADED` (severity or remedy corrected), or `CLOSED` (already fixed on current baseline).
7. **Write verdict where the claim lives**: Backfill the review report or finding table with exact evidence pointers.
8. **Do not repair in the same pass**: Product fixes belong to a separate `dfs-exec` step.
9. **Falsify the measurement harness first** (§3) before accepting any 0% lift or wipeout benchmark verdict.

---

## 2. Five Zero-Cost Probe Recipes

Every probe is read-only against production state, uses zero paid API calls, and leaves zero files behind:

1. **Throwaway In-Package Behavior Probe**:
   - Place `zz_probe_<topic>_test.go` (in-package so unexported symbols are accessible) or `tmp_probe_<topic>.py` to test one claim via minimal input and logged observable.
   - Run narrow (`GOWORK=off go test ./<pkg> -run TestProbe_<Claim> -v -count=1`), immediately `rm -f <probe>` in the same chain, and confirm clean `git status`.
2. **Query-Plan Probe for Declared Capacity**:
   - Replicate the exact DDL into a scratch SQLite DB, seed `N` rows in the claimed state, and run `EXPLAIN QUERY PLAN` on the exact hot-path SQL.
   - `SEARCH <table> USING INDEX ...` confirms index backing; `SCAN <table>` proves full-table scan. Grep DDL for `CREATE INDEX` to cite root cause + plan row together.
3. **Observability-Surface Probe**:
   - Grep both the **exposition function** (rendered output) and every increment site. Distinguish *computable* (internal getter exists) from *exposed* (actually rendered in output).
4. **Absence Probe**:
   - Record the exact negative-search command (`grep -rn '<symbol>' ...`) returning `0` hits so any reviewer can reproduce it verbatim.
5. **Gate-Enforcement Probe (Declared vs Enforced)**:
   - Locate both the gate artifact AND what invokes it (CI workflow, `git config --get core.hooksPath`, Makefile). A gate only invoked manually is **advisory**, not enforced.

**Probe Discipline**: One probe, one claim; report the raw observable verbatim; probe the code rather than re-reading prose when documentation disagrees.

---

## 3. Falsify the Evaluation Harness Before Judging Capability (MUST)

When a benchmark/eval reports 0% lift, total wipeout, or an implausible `1.00`, do NOT blame capability or burn paid API calls re-running:
1. **State Prior Expectation First**: Write the minimum pass rate expected on straightforward in-domain tasks; severe conflict indicts the harness first.
2. **Zero-Cost Probes First**: Isolate `input -> intermediate state -> graded output` with deterministic local scripts.
3. **Falsify One Layer at a Time** in strict order: `Corpus Hygiene -> Observation Channel -> Scoring Metric -> Query/Model Behavior` (never stack two fixes in one run).
4. **Invalidate Tainted Runs Explicitly**: Label harness-tainted runs `INVALIDATED (root cause)` and treat only post-fix runs as the decision baseline.

### Three RAG / Retrieval Evaluation Gates
- **Gate 1 — Corpus Hygiene**: Verify explicit extension allowlist and exclusion of hidden IDE/VCS dirs (`.git/`, `.claude/`, etc.) and `.db`/`.db-wal` files. Proof: two back-to-back index builds produce `0 docs / 0 chunks` on run 2 with identical SHA-256 fingerprint.
- **Gate 2 — Observation Channel**: Grade raw collected tool outputs, never truncated runtime trace strings (e.g. `512B` cap slicing `1.5KB` JSON hits). Proof: `parsed_hits(full_output) == parsed_hits(trace_detail)`.
- **Gate 3 — Span Coverage Scoring**: When retrieved chunks are wider than ground-truth answer spans, IoU penalizes valid hits (`~0.09..0.25`); grade with per-want recall coverage (`|want ∩ ∪got| / |want|`, capped at `1.0`).

---

## 4. Nine Audit Verification Pitfalls

1. **Doc comment vs implementation**: Check lexical scope of budget counters (loop-local variables reset each iteration).
2. **"Same shape" != "same content"**: Equal DB row counts do not prove byte identity; run hash/`cmp`.
3. **Byte caps are not time limits**: Size bounds memory, never wall-clock duration (`timeout * retries` is worst-case).
4. **Unset config keys masquerading as broken eviction**: Verify `config --get <key>` is set before blaming GC/TTL code.
5. **Hypothetical future I/O vs present in-memory reality**: Downgrade/refute P1 claims when all registered implementations are sub-millisecond in-memory ops.
6. **Microsecond mutex hold vs macroscopic contention**: Compute actual hold time (`< 1 us`) and arrival rate before accepting lock-contention P1s.
7. **Wrong registered remedy for a real defect**: Derive the fix from code read (e.g., field is masked, real gap is missing origin gate) and regrade the entry.
8. **Adjudicating deviation rationales**: Verify subagent claims ("flag Y required / version X broken") against primary upstream release notes or real CLI output, not plan assumptions.
9. **Comparative mutation proof for weak-test claims**: Prove a test replacement by one mutation where the old assertion stays green and the new assertion goes red.

---

## 5. Context Anchor Verification (Re-Onboarding Drift Audit)

When auditing `AGENTS.md` / `.agent-context.md` for drift:
- Run the anchor's exact test command verbatim (flags like `GOWORK=off`, `-race`, `-count=1` are load-bearing) and verify `git branch --show-current` before and after.
- Probe **4 drift classes**: (1) `file:line` hop (grep symbol name), (2) hardcoded literal -> config (read call site), (3) per-package file inventory (list directory), (4) enumerated ranges/counts (scan `docs/adr/`, config keys, versions).
- Recompute prod vs test file counts, LOC splits, and `func Test` counts; report files near per-file line ceilings (e.g. `395/400`) as headroom.

---

## 6. Verification Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"The review finding sounds plausible, so I'll patch code right away."* | Ghost-defect chasing from hallucinated comments. | Read code and run negative-search/probe proof first; label unreachable claims `REFUTED`. |
| *"I can verify this claim while cleaning up the function."* | Observer effect confounds the baseline. | Keep verification strictly read-only; zero production edits. |
| *"Prose explanation of absence is enough."* | Unreproducible subjective claims. | Quote the exact zero-hit negative-search command. |
