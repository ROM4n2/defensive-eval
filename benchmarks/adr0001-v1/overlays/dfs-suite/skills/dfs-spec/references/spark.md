# Spark Mode: Exploratory Sizing & Design Specifications (`references/spark.md`)

Load this reference when `dfs-spec` is turning a fuzzy idea, new feature request, or feasibility question into a grounded design specification.

---

## 1. The 5-Phase Idea Sizing State Machine

`Phase 1: Classification` -> `Phase 2: Codebase & Docs Grounding` -> `Phase 3: Dual-Lens Trade-Off Matrix` -> `Phase 4: Spec Generation & Self-Review` -> `Phase 5: Handoff Gate`

### Phase 1: Intent Scoping & Three-Path Classification
Classify upfront and announce before doing heavy work:
- **Spike** (feasibility / cost question): Present a 2–3 sentence probe plan, get user nod, investigate, and report recommendation (no spec document).
- **Bounded** (small, self-contained behavior): Clarify open questions, present a 2–3 paragraph design in chat, get approval. If it stays single-file with zero interface/schema impact, proceed to `dfs-exec`; otherwise hand off to `dfs-plan`.
- **Architectural** (new subsystem, cross-layer contract, schema, or irreversible choice): Execute Phases 2–5 in full.

### Phase 2: Codebase & Primary Docs Grounding
1. Inspect existing repository modules, manifest dependencies, and standard library capabilities before inventing abstractions.
2. Query `context7` (or `fetch` primary vendor docs) to confirm real API capabilities and constraints for any external library under consideration.
3. Cite existing patterns or prior art found in the repository.

### Phase 3: Socratic Dialogue & Dual-Lens Trade-Off Matrix
- **Step 0 — User Value & Journey**:
  1. *Real Problem vs Imaginary Need*: Who is the target user? Under what exact workflow? What is the cost of doing nothing?
  2. *Core Journey*: Minimal steps (`<= 3` steps) to reach value; identify cognitive friction and recovery paths.
- **Step 1 — Technical Approaches (2–3 Distinct Options)**:
  - **Option A (Minimalist)**: Lowest complexity, zero new dependencies, standard library first.
  - **Option B (Domain-Native)**: Deep reuse of existing repository engines/abstractions.
  - **Option C (Extensible)**: Pluggable architecture justified only when concrete near-term variants exist.
  - Render a trade-off matrix comparing Complexity, Operational Cost, and YAGNI Risk, state `-> Recommended`, and record the user's choice.

### Phase 4: Spec Generation & Self-Review
On approach approval, write `docs/specs/YYYY-MM-DD-<topic>-design.md` using the Spec Schema in §4 below. Self-review to guarantee zero `TODO`/`TBD` markers, zero internal contradictions, and zero hidden scope creep.

### Phase 5: Single-Direction Handoff Gate
- Multi-file, interface, schema, or gate work MUST hand off to `dfs-plan`.
- Single-file bounded tweaks with zero interface/schema impact may proceed to `dfs-exec` after explicit approval.

---

## 2. AI Agent & Harness Architecture Guardrails (11-System Empirical Baseline)

When designing an AI agent, runtime harness, or retrieval pipeline, enforce these four baselines:
1. **Zero Black-Box Agent Frameworks in Core Loops**: Avoid LangChain, LangGraph, CrewAI, or AutoGen for core execution loops; they obscure token budgets, break prompt caching, and hinder deadlock debugging. Build on native concurrency (`asyncio` / `Promise` / Go `goroutine` + `context.WithCancelCause`) with a flat **Middleware Pipeline** once `>= 3` orthogonal turn controls exist.
2. **Zero Vector RAG Over Mutating Source Code**: Use deterministic lexical/structural navigation (`ripgrep`, `glob`, AST/tree-sitter, repo `AGENTS.md`) for live source code. Reserve FTS5 + vector hybrid retrieval strictly for static/semi-static documentation corpora.
3. **Bit-Perfect Prefix Normalization (KV Cache Economics)**: Deterministically sort tool schemas and freeze static system-prompt prefixes across turns. Never inject per-turn timestamps, random UUIDs, or mutating memory blobs into the system prefix.
4. **Tool Poka-Yoke & Deferred Discovery (`> 15` Tools)**: Above 15 tools, mandate deferred on-demand loading (`tool_search`) so schemas do not consume >40% of context. Split mutually exclusive parameters into separate single-purpose tools, constrain finite string arguments to closed enums, and return structured error JSON with `suggested_action`.

---

## 3. Worked Classification & Sizing Examples

- **Input A**: *"Can we cut cold-start below 200 ms?"* -> **Spike**: present a 2–3 sentence probe plan, get nod, measure, and report — no spec document.
- **Input B**: *"We want a pluggable storage layer."* -> **Architectural**: Phases 2–5. Trade-off matrix:

| Option | Complexity | Startup Cost | Verdict |
|---|---|---|---|
| A. Minimalist: stdlib `dbm` only | Lowest | None | Rejected — no query support |
| B. Domain-Native: reuse existing SQLite engine | Medium | Reuses existing open path | **Chosen** |
| C. Extensible: pluggable driver registry | Highest | None | Rejected — YAGNI at one backend |

---

## 4. Compact Spec Schema (`docs/specs/YYYY-MM-DD-<topic>-design.md`)

```markdown
# Design Specification: {Feature / Topic Title}

**Date**: {YYYY-MM-DD} | **Status**: DRAFT | APPROVED | **Target Path**: `docs/specs/{YYYY-MM-DD}-{topic}-design.md`

## 1. Problem Statement & User Value
- **Why build this**: {Real user pain point or operational need}
- **Target Scenario & Persona**: {Who uses this and under what conditions}
- **Cost of Doing Nothing**: {Why current workarounds fail}

## 2. User Journey & Core Flow
- **Happy Path (`<= 3` steps to value)**: 1. Trigger -> 2. Interaction -> 3. Outcome
- **Friction Points & Recovery**: {Error messages, retry paths, mental-model alignment}

## 3. Architecture & Data Models
- **Components & Boundaries**: {Modules, responsibilities, public signatures}
- **Data Types & Persistence**: {Schemas, state transitions, invariants}
- **Integration Points**: {Internal APIs, stdlib, existing dependencies}

## 4. Edge Cases & Resilience
- **Transport / I/O Drops**: {Timeouts, bounded retries, backoff}
- **Concurrency & Races**: {Lock scope, cancellation, idempotency}
- **Error Boundaries**: {Permanent vs retryable classification, cleanup on cancel}

## 5. Test Strategy
- **Unit & Contract Tests**: {Core behaviors and boundary extremes}
- **Integration Scenarios**: {End-to-end flows}
- **Verification Commands**: {Exact CLI commands}

## 6. Fog of War & Out of Scope
- **Fog of War (Deferred Unknowns)**: {Open questions gated on later evidence}
- **Explicit Non-Goals**: {Features deliberately excluded from this milestone}

## Self-Review Checklist
- [ ] Zero `TODO` / `TBD` placeholders
- [ ] Ladder of Reuse verified (stdlib / existing modules preferred)
- [ ] Four Known Defect Classes addressed or marked N/A
```

---

## 5. Spark-Specific Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"I'll add flexible abstractions now in case we need Kafka later."* | YAGNI bloat and maintenance drag. | Propose Minimalist Option A first; enforce Ladder of Reuse. |
| *"The user asked a quick feasibility question; I'll write a 200-line spec."* | Process bureaucracy stalls velocity. | Honor Three-Path Classification: Spikes get a 2–3 sentence probe plan. |
