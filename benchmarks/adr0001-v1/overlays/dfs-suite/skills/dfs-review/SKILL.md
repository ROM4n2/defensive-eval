---
name: dfs-review
description: "Run a strictly read-only semantic diff review, verify audit claims with physical evidence, or coordinate a bounded 2-3 specialist audit on multi-domain changes before merge. NOT for editing code or applying fixes (use dfs-exec), diagnosing runtime failures or outages (use dfs-debug), pre-code planning (use dfs-plan), or designing new architecture (use dfs-spec)."
license: MIT
metadata:
  version: 4.2.0
  platforms: linux, macos, windows
  hermes:
    tags: [code-review, evaluator, read-only, verification, red-card, multi-domain-audit]
    related_skills: [dfs-exec, dfs-debug, dfs-plan]
    mcp_tools: []
---

# DFS-REVIEW: Read-Only Semantic Evaluator, Claim Verification & Multi-Domain Audit

Perform strictly **read-only** semantic diff evaluations at Milestone or PR boundaries, verify disputed or `UNVERIFIED` audit claims with physical evidence, and coordinate exception-only 2–3 specialist audits when a change spans multiple orthogonal domains.

## [MUST] Read-Only Evaluator & Mechanical Offloading Invariants

1. **Strictly Read-Only**: The Evaluator ONLY reports findings; the caller fixes. NEVER edit, patch, or commit production files during `dfs-review`.
2. **Evidence-Backed Red Cards**: Every Red Card MUST cite `file:line` and a concrete failure input -> wrong outcome. If no concrete failure scenario can be constructed, demote to Yellow Card or drop.
3. **Offload Mechanical Checks, Never Blind-Trust Prose**: Skip full-suite test re-runs and style/structure checks explicitly covered by the executed `dfs-cli check` / `dfs-cli run` receipts. DO directly inspect key test assertions (against dead-green/vacuous tests) and high-risk boundary, error, and teardown code in the diff.
4. **Coverage-Aware Red Cards 1–5**: Skip Red Cards 1–5 **ONLY** when explicitly covered by actually executed mechanical gates. If no gate ran, or only unit tests ran, **NEVER assume** naked concurrency, lock-across-I/O, or silent error swallowing (Red Cards 2–4) are covered — audit them directly.

---

## Scope Gate — Select Review Mode

| Change / Request Shape | Mode | Load Reference / Template |
|---|---|---|
| Pure docs / metadata / comments (0 logic) | Inline hygiene check (no subagent) | Stay in `SKILL.md` |
| Single-surface Milestone or PR | **1 Cold Read-Only Evaluator** (default) | [templates/code-reviewer-prompt.md](templates/code-reviewer-prompt.md) |
| Acceptance, PR merge readiness, or receipt compatibility | **Independent Acceptance Evidence** | [references/acceptance.md](references/acceptance.md) |
| Disputed / `UNVERIFIED` finding, backlog batch re-check, or counter-intuitive 0% eval result | **Physical Claim Verification** | [references/verify.md](references/verify.md) |
| Diff spans `>= 2` orthogonal specialist surfaces (e.g. SQL + Concurrency + UI) | **Exception-Only Multi-Domain Audit (2–3 seats max)** | [references/team-seats.md](references/team-seats.md) |

---

## The 4-Step Milestone / PR Evaluation Procedure

`Step 1: Locate Diff & Gate Scope` -> `Step 2: Standards Fallback` -> `Step 3: Cold Read-Only Evaluation` -> `Step 4: Verdict & Hand-Back`

### Step 1: Locate Diff & Declare Mechanical Gate Scope
- Pass `worktree_dir`, `base_sha`, and `diff_scope` so the Evaluator pulls `git diff --stat` and per-file `git diff` directly via read-only commands (eliminating paste-truncation blind spots). Inline-paste diffs ONLY for tiny changes (a few dozen lines) or environments lacking read-only shell access.
- Attach executed checks with their exact commands, results, scope and tree/SHA. Label Builder `dfs-cli run` evidence as `quick`. For merge readiness, separately record independent acceptance on the tested candidate, or `unverified`; follow [references/acceptance.md](references/acceptance.md).

### Step 2: Pull Applicable Standards (Only Missing Delta)
- Honor repo-local linters, `AGENTS.md`, and `INVARIANTS.md` first.
- Fall back to reading `~/.config/dfs/standards/<lang>.md` **only** for touched languages lacking repo-local rules.

### Step 3: Execute 1 Cold Read-Only Evaluation
- Dispatch 1 isolated subagent with read-only tools only (`delegate_task` or native subagent tool) using [templates/code-reviewer-prompt.md](templates/code-reviewer-prompt.md).
- **Single-Context Fallback (Multi-Client Rule)**: On clients lacking subagent dispatch, perform the exact same structured read-only rubric pass in-thread using [templates/code-reviewer-prompt.md](templates/code-reviewer-prompt.md) and label the output header **`SINGLE-CONTEXT FALLBACK`**.
- **Always Audit Semantic Red Cards 6–10**:
  6. *Dead-green / vacuous / presence-only tests* (empty loops, copied logic, `assert size > 4000` without SSOT provenance).
  7. *Error-classification width* (permanent bugs mapped to retryable `503`/`429` without logging root cause).
  8. *Cancelled-context teardown* (closing DB/network write executed on already-cancelled `ctx`).
  9. *Progress / state semantics* (per-run deltas where consumers expect absolute state; broken `kill -9` / single-flight).
  10. *Quantity dimension / SSOT drift* (`ratio > 1` into `0..1`/`0..100%` sink without clamping; hardcoded report numbers).
- **Test-Authenticity Audit (MUST)**: Flag `[VACUOUS_TEST]` shapes (assertion-free `test_*` bodies, stub/elision comments standing in for logic) and any newly added skip marker (`@pytest.mark.skip`, `@unittest.skip`, `t.Skip(`, `xit`) — the structure and stop gates catch the mechanical cases, the Evaluator catches the semantic disguises (a test that asserts a constant, or mocks the very unit under test).
- Verify `Consumes:`/`Produces:` contract monotonicity, Deviation Table honesty, and explicit **Residual Unknowns**. Before raising a Spec-violation Red Card against an ADR clause, check the plan file for an explicit `## ADR Waivers` section.

### Step 4: Process Verdict & Hand Back
- **`CLEAN PASS`**: Report the audited SHA and scope. A clean semantic review and a green Builder quick check do not establish merge readiness; use repository policy and independent acceptance evidence.
- **`APPROVED WITH NOTES`** (mutually exclusive binary fork):
  - **Accept as-is (Default)**: Yellow Cards are non-blocking. Do NOT edit code; report them as optional follow-ups against the audited `HEAD`.
  - **Opt-in patch**: Any post-review code edit (even minor Yellow Card fixes) invalidates the prior `APPROVED WITH NOTES`. The caller must re-run `dfs-cli run` and dispatch a fresh cold `dfs-review` on the new `HEAD`.
- **`REJECTED (RED CARD)`**: Return `file:line` blockers and failure scenarios to the caller (caller fixes via `dfs-exec`, re-runs `dfs-cli run`). Route disputed or `UNVERIFIED` claims to [references/verify.md](references/verify.md) before patching.

---

## [ANTI] Common Rationalizations & Anti-Patterns

| Rationalization | Real Hazard | Defensive Guard (MUST) |
|---|---|---|
| *"I'll dispatch a reviewer after every 20-line edit."* | Multiplies cold-start token cost across trivial intermediates. | Evaluate once per Milestone or PR boundary. |
| *"I'll re-run the entire test suite — or blindly trust the receipt prose."* | Blind-burn wastes tokens; blind-trust misses vacuous tests. | Skip full-suite re-runs; read key assertions and boundary code directly. |
| *"Let me fix the Red Card I just found while reviewing."* | Observer effect destroys independent read-only evaluation. | Report findings only; ZERO source edits inside `dfs-review`. |
| *"Mechanical gates ran, so let me still write prose nitpicks on formatting."* | Token-cost regression for deterministic AST/lint checks. | Offload structural/style rules to `dfs-cli check`. |
| *"The suite is green, so the tests must be real."* | Assertion-free or self-mocking tests pass forever. | Audit test authenticity (Red Card 6 + skip-marker scan) on every review. |

---

## Checkable Completion Criterion

- Zero production source files modified during the review, verification, or multi-domain audit pass.
- Binary verdict returned (`CLEAN PASS` | `APPROVED WITH NOTES` | `REJECTED (RED CARD)`) with zero performative compliments, explicit `Residual Unknowns`, and `file:line` + failure scenarios for every Red Card (marked `SINGLE-CONTEXT FALLBACK` if run in-thread).
- For `verify` mode: every evaluated claim carries binary physical proof (`CONFIRMED` / `REFUTED` / `REGRADED` / `CLOSED`) with reproducible commands.
- For `team-seats` mode: `<= 3` seats dispatched with artifact-based skip receipts, P0/P1 skeptic-verified, and collapsed findings `M < N`.
- Verdict references the exact audited `HEAD`; report acceptance separately and never carry either result over to an unverified new candidate.
