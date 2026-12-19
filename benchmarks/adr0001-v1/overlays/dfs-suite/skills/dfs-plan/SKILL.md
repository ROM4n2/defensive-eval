---
name: dfs-plan
description: "Load FIRST before editing whenever adding a new feature, CLI flag, config option, schema/state field, or making a multi-file/cross-module change without an existing locked plan. Locks interfaces, edge-case tests, and verification target before code, with a Track 0 fast-path for localized 1-2 file fixes. (Not for single-file bug triage: use dfs-debug; not for already-locked plans or pure refactoring: use dfs-exec; not for read-only review: use dfs-review.)"
license: MIT
metadata:
  version: 4.2.0
  platforms: linux, macos, windows
  hermes:
    tags: [planning, contract, repo-audit, milestones, test-targets]
    related_skills: [dfs-spec, dfs-exec, dfs-review]
    mcp_tools: [context7]
---

# DFS-PLAN: Read-Only Repo Audit & Implementation Contract

Audit the repository read-only and turn approved requirements into an executable contract sized to the change — without SDD markdown bloat or copy-pasted subagent prompt scaffolds.

> **Examples & Schema**: Worked Track S/M and Track L examples live in [references/plan-example.md](references/plan-example.md); the Track L milestone spec schema lives in [templates/plan-schema.md](templates/plan-schema.md).

## [MUST] Contract-Before-Code & Track Sizing

**NO multi-file, interface, schema, or gate edit starts without a locked contract** — public interfaces, Test List, and one verifiable test target per milestone. Pick the lightest track that fits:

| Track | Scope | Plan Artifact |
|---|---|---|
| **Track 0: Fast-Path Exit** (localized `1–2` files, no new config/schema/fork) | Small bugfix or localized compatibility fix discovered on first file read | **3-line Inline Contract** (target symbol, edge-case tests, verify cmd); skip repo-wide audit boilerplate (`git log`, docs/CHANGELOG sweeps) and proceed straight to TDD |
| **Track S/M** (bounded feature or `<= 5` files, single-turn delivery) | Bounded feature, CLI flag, or tightly coupled multi-file fix | **Inline Contract** in chat (no `.dfs/plans/*.md` file) |
| **Track L** (`> 5` files, multi-milestone `>= 2`, or cross-session handoff) | Multi-milestone architectural/schema/gate delivery | Milestone spec ([templates/plan-schema.md](templates/plan-schema.md)) |

> **Escalation Precedence**: Reserve **Track L** markdown plan files for multi-milestone (`>= 2` milestones) or `> 5`-file changes that genuinely need cross-session handoff. For bounded single-turn tasks (`<= 5` files), keep the contract inline — and downgrade to **Track 0** as soon as initial file inspection confirms a localized 1–2 file fix.

## [MUST] Planning Guardrails

- **Read-Only Planning**: Do NOT edit production source files until the contract is locked (exiting `dfs-plan` into execution).
- **No Hand-Maintained Scope Lists**: Never pre-declare a file whitelist. Git is the scope record — `git status` / `git diff` show exactly what changed, and `.dfs.toml` (`protected_paths`, `max_files`, `max_changed_lines`) guards the red lines in the background. Keep each milestone small enough that its diff stays inside the configured budget.
- **Protected Paths Are Off-Limits**: Never schedule edits to `.github/workflows/**`, `.dfs.toml`, hook configuration, or lockfiles; `dfs-cli check --mode stop` blocks them, and a blocked turn is wasted work.
- **Resolve Single Forks Inline**: If repo inspection uncovers an unexpected single architectural fork, ask the user **one concise question** with a `-> Recommended` option inline, record the answer under `Decisions Closed`, and continue planning. Do **not** bounce back to `dfs-spec` unless fundamental requirements collapse.
- **Standards Fallback**: Honor repo-local linters, `AGENTS.md`, and `INVARIANTS.md` first. Consult `~/.config/dfs/standards/<lang>.md` **only** for touched languages lacking local rules.

---

## The 3-Phase Planning Protocol

### Phase 1: Read-Only Repo Audit & Symbol Verification
1. **Verify Physical Symbols**: Inspect target files, callers, and test harnesses directly via file-read and search tools; never guess file paths, signatures, or helper names.
2. **Verify External APIs**: When introducing or changing external library usage, query `context7` to verify exact version-compatible signatures.
3. **Locate Invariants Anchor**: Cite the repository's anchor (`AGENTS.md` / `CLAUDE.md` / `INVARIANTS.md`) by path — never copy-paste project rules into plans or briefs.

### Phase 2: Contract Formulation (Inline or Track L)
1. **Required Fields** (Track S/M and Track L; Track 0 uses the 3-line form above):
   - **Interfaces**: `Consumes:` (traced to physical `file:line`) and `Produces:` public signatures.
   - **Test List & Risk Tags**: Contract behaviors to test first, plus tags for high-risk classes (`corruption_dedupe`, `state_edge`, `error_class`, `human_parser`, `ssot_numeric`).
   - **Verification Target**: The exact path passed to `dfs-cli run <target>` for fast milestone feedback (test file, directory, or package; never `-` flags, shell metacharacters, or paths outside the repo), plus **bare `dfs-cli run` (no target path)** at turn end to record the Stop-gate receipt.
   - **Branch**: Isolated `<type>/<slug>` (never `main`/`master` unless explicitly authorized `release` or `docs-bookkeeping`).
   - **Reference Artifacts (`reference_artifacts`, optional)**: Whenever non-lossy external artifacts exist, list their exact repo-relative paths so downstream execution reads the source artifact rather than relying on prose summaries.
2. **Track L Additions** ([templates/plan-schema.md](templates/plan-schema.md)):
   - Write pre-branch plans strictly under `.dfs/plans/<YYYY-MM-DD>-<slug>.md` and add that directory to `.git/info/exclude` (never the tracked `.gitignore`). NEVER create untracked `docs/plans/*` files or edit `docs/plans/README.md` while on `main`.
   - Slice into cohesive **Milestones** (one module or vertical slice per milestone — **never** 2–5 minute micro-tasks or copy-pasted prompt scaffolds).
   - If relaxing or waiving a mandatory clause of a committed ADR without amending the ADR file, include a `## ADR Waivers` block (`Waives: ADR-XXXX (<clause>) — <rationale>`) in the plan file.
   - Quarantine unresolved downstream unknowns in **Fog of War**; record deliberate deferrals in **Deferred Gap Register** (`gap | why deferred | trigger | owner`); backfill the **Deviation Table** (`planned | actual | why`) inside the private plan file as execution drifts.

### Phase 3: Handoff to `dfs-exec`
- **Multi-milestone plans (`>= 2` milestones) or plans preceded by `dfs-spec`**: Recommend starting `/dfs-exec` in a **fresh, clean session**. End with a copy-pasteable 4–6 line **Fresh Session Launch Block**:
  - Target feature branch (`<type>/<slug>`)
  - ADR / plan doc path(s)
  - Per-milestone `dfs-cli run <target>` commands
  - Mandatory `reference_artifacts` (if any; read in full before editing)
  - Starting milestone (`M1`)
- **Lightweight single-milestone or autonomous single-turn tasks (`1` milestone, no prior `dfs-spec`)**: Exit `dfs-plan` directly into in-session `dfs-exec` TDD execution (minimal diff, permanent regression tests, and **bare `dfs-cli run`** at turn end to record the Stop-gate receipt) — do not pause for ceremony when the contract is already unambiguous.

---

## [ANTI] Common Rationalizations & Anti-Patterns

| Rationalization | Real Hazard | Defensive Guard (MUST) |
|---|---|---|
| *"Let me slice one feature into 10 micro-tasks with prompt scaffolds."* | Prefix-cache thrashing and stale markdown checklists. | Slice by cohesive Milestone; keep the plan structural and short. |
| *"Track S/M still needs a 200-line implementation plan document."* | Bureaucracy takes longer than the implementation itself. | Use an Inline Contract in chat for bounded `<= 5`-file single-turn changes. |
| *"I'll enumerate every file I might touch so nothing escapes."* | A hand-maintained whitelist rots on the first surprise file and adds zero enforcement. | Let `git diff` report scope; rely on `.dfs.toml` budgets for blast radius. |
| *"I'll infer existing function signatures without reading the files."* | Phantom coupling to non-existent helpers or wrong paths. | Trace every `Consumes:` signature to its physical `file:line` in Phase 1. |
| *"I found one small ambiguity, so I'll bounce back to `dfs-spec`."* | Ping-pong ceremony stalls momentum on minor decisions. | Resolve a single fork inline with one `-> Recommended` question and log it in `Decisions Closed`. |

---

## Checkable Completion Criterion

- Read-only audit completed prior to contract lock: every `Consumes:` symbol and target path verified against the physical repository before any production edits.
- Every milestone defines `Interfaces`, `Test List`, and verification path (`dfs-cli run <target>` for feedback + **bare `dfs-cli run`** to record the Stop receipt); zero `TODO`/`TBD` markers.
- Track 0 / Track S/M inline contract locked without unnecessary `.dfs/plans/` file bloat, OR Track L milestone spec written under `.dfs/plans/` (for `>= 2` milestones / `> 5` files) and excluded via `.git/info/exclude`.
