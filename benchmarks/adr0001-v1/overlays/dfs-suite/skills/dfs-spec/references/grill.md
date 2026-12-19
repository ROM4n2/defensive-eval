# Grill Mode: Socratic Stress-Testing & Dual-Lens Panel (`references/grill.md`)

Load this reference when `dfs-spec` is stress-testing an existing proposal, architecture, or design for hidden trade-offs, failure modes, and irreversible commitments.

---

## 1. Two-Track Grill Triage

Determine scope immediately before running heavy rounds:

| Track | Proposal Scope | Workflow | Deliverable |
|---|---|---|---|
| **Track 1: Lightweight Trade-Off** | Parameter tuning, library choice, localized refactoring approach, bounded fix direction. | Single-turn structured Pros vs Cons with explicit `-> Recommended` choice. Resolve in chat. | Explicit in-chat consensus (**no ADR generated**) |
| **Track 2: Architectural Watershed** | Subsystem restructuring, protocol/storage changes, concurrency invariants, irreversible boundaries. | Full Dual-Lens Socratic Inquiry + Stage 2.5 Defect Check + numbered Frontier rounds. | Numbered repo-local MADR (`docs/adr/NNNN-<slug>.md`) |

```text
                User proposes an approach / architecture
                                  |
                  +---------------+---------------+
                  v                               v
     [User & Product Experience]       [Technical & Systems Rigor]
     - Real pain vs imagined need      - Concurrency, lock scope, races
     - Journey friction & recovery     - Query cost, timeouts, retries
                  +---------------+---------------+
                                  v
                     Lead Socratic Inquisitor
                     - Distill 1-2 frontier decisions
                     - State -> Recommended option
                                  v
                           Human decides
                                  v
               Track 1: Lock in chat | Track 2: Write ADR
```

---

## 2. Stage 1: Selective Dual-Lens Fan-Out (Complex Proposals Only)

Skip Stage 1 for small or localized decisions — dispatching five specialists on a two-file design manufactures filler findings. For genuinely complex multi-surface proposals, dispatch only the lenses the proposal actually touches:

| Lens | Base Agent Hint | Grills On |
|---|---|---|
| Product & UX | `product-ux` | Real pain vs imagined need, journey friction, mental model, failure clarity |
| Frontend & State | `frontend-architect` | State machine consistency, async races, offline/reconnect, render cost |
| Backend & Concurrency | `code-reviewer` | Thread/goroutine lifecycle, lock scope, transaction boundaries, silent errors |
| Storage & DBA | `dba-optimizer` | Schema shape, index coverage, query cost, lock ordering |
| SRE & Resilience | `sre-resilience` | Downstream timeouts, bounded retries, failure modes, resource bounds |

### Runtime-Neutral Subagent Dispatch & Read-Scope Rule
- **Runtime-neutral first**: Use `delegate_task` (or the runtime's native subagent tool) carrying the lens's explicit `Grills On` scope — the base agent name does not define the job.
- **Fallback**: On runtimes without subagent dispatch, evaluate each touched lens sequentially in-thread and label the pass `SINGLE-CONTEXT FALLBACK`.
- **Read-scope disclosure (not restriction)**: Declare the target files upfront; require every seat to list each file and line range it inspected, with a one-line justification for any outside-target read. A finding backed by zero file reads is suspect.

---

## 3. Stage 2: Codebase Context & The Ladder of Reuse

Challenge every proposed component against the **Ladder of Reuse**:
- **Level 0 (YAGNI / User Value)**: Does this solve a real user problem or an imagined future requirement?
- **Level 1 (Stdlib / Existing Code)**: Can the standard library or an existing repo module solve this in a few lines?
- **Level 2 (Existing Dependencies)**: Can an already-installed dependency satisfy this without adding a new package?
- **Level 3 (Minimal New Code)**: Justify new code or dependencies only after Levels 0–2 fail.

---

## 4. Stage 2.5: Four Known Defect Classes (MUST)

Every Track 2 grill MUST interrogate these four defect classes (each previously shipped through a green test suite) and either answer them in the design or explicitly record N/A with a reason:

| # | Defect Class | Question to Ask | Field Evidence |
|---|---|---|---|
| 1 | **Error-classification width** | Which failures in this catch/handler are *permanent* vs *retryable*? What does the retrying caller actually read — only a status code, or a logged root cause? | `except Exception -> 503` turned misconfiguration and index bugs into "retry later"; the caller read only the status code while the service logged nothing, leaving the bug with no landing point. |
| 2 | **Cancelled-context teardown** | On cancel/abort paths, which context does the *closing write* use? | Passing an already-cancelled `ctx` to the final status UPDATE caused `database/sql` to abort before acquiring a connection; the job stayed `running` forever. |
| 3 | **Progress semantics** | Does this counter represent "what this run did" or "absolute state"? Is it still true after a *resume* and a *no-op run*? | Per-run counters logged `0/0` on an already-complete job and `24%` on a newly finished resumed job. Absolute coverage is required. |
| 4 | **One rule, two implementations** | How many places implement this threshold/rule? Can they drift, and which one do tests pin? | A boundary rule implemented in two places disagreed on equality (`>=` vs `>`); tests pinned only one side, causing silent polarity inversion. |

---

## 5. Stage 3: Frontier Round Protocol

For the first round, ask what core value is lost if omitted and whether deletion or deferral beats adding scope; synthesize findings into **1–2 tight numbered decisions per round**:

```markdown
[?] **Q1 - <Product / UX Decision>**: <Concise question exposing friction or value assumption>
  - Option A: [Minimalist / high-value path]
  - Option B: [Higher-complexity path]
-> **Recommended**: Option A — [First-principles rationale]

---

[?] **Q2 - <Systems / Architecture Decision>**: <Concise question on failure recovery, concurrency, or data model>
-> **Recommended**: [Concrete defensive strategy]
```

Recompute the frontier after each human answer. Close the cone only when every open decision carries a human-confirmed choice.

---

## 6. Stage 4: Consensus Lock & Repo-Local ADR

- **Track 1**: Summarize the locked `-> Recommended` decision in chat and proceed to `dfs-plan` (or `dfs-exec` for single-file bounded changes).
- **Track 2**: Scan `{repo_root}/docs/adr/` for `[0-9]{4}-*.md`, assign the next sequential `NNNN`, and write `{repo_root}/docs/adr/NNNN-<kebab-slug>.md` using [templates/adr-template.md](../templates/adr-template.md). Update `docs/adr/README.md` if present, then hand off multi-file/interface/schema work to `dfs-plan`.
