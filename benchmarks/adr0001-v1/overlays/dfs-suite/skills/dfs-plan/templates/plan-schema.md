# Track L Milestone Spec Schema (`templates/plan-schema.md`)

Use this lean schema **only for Track L** (`> 5` files, cross-layer, or schema/gate work). Track S/M uses an Inline Contract in chat. Never embed copy-pasted subagent prompt scaffolds or micro-task checklists, and never pre-declare a file whitelist — Git reports scope, `.dfs.toml` guards the blast radius.

```markdown
# [Feature Name] Milestone Spec

> **Goal**: [One sentence]
> **Spec / ADR**: [Link to `docs/specs/...` or `docs/adr/NNNN-...`]
> **Reference Artifacts (`reference_artifacts`, optional)**: [Repo-relative paths to non-lossy source artifacts — e.g., API schemas, `.proto`/DDL specs, design mockups — that cannot be faithfully summarized in prose]
> **Invariants Anchor**: [Path to `AGENTS.md` / `INVARIANTS.md` — cite, do not restate]
> **Branch**: `<type>/<slug>` (from `main`/`master`, landed via PR; or explicit `release` / `docs-bookkeeping`)
> **Protected Paths (do not touch)**: `.github/workflows/**`, `.dfs.toml`, hook config, lockfiles

## Decisions Closed
- [ADR-xxxx or inline fork]: [1-line outcome]

## ADR Waivers (Include Only When Waiving a Committed ADR Clause)
- `Waives: ADR-XXXX (<clause>) — <rationale>`

## Milestones (Executed Warm in Sequence unless Disjoint Parallelism Explicitly Justified)

### M1: [Cohesive Module / Vertical Slice] [Mode: AFK | HITL]
- **Interfaces**:
  - Consumes: `<existing signature at file:line>`
  - Produces: `<new or changed public signature>`
- **Test List (Contract First)**:
  1. `<behavior / edge case 1>`
  2. `<failure / error-classification case>`
- **High-Risk Classes**: `none | corruption_dedupe | state_edge | error_class | human_parser | ssot_numeric`
- **Verify (`dfs-cli run <target>`)**: `<repo-relative test file / directory / package path>`
- **Expected Blast Radius**: `<module list>` (a diff that outgrows `.dfs.toml` `max_files` / `max_changed_lines` means the milestone was mis-sliced)

## Fog of War (Unblocked Only After Upstream Resolves)
- **[Unknown]**: [Blocking question]

## Deferred Gap Register
| Gap | Why Deferred | Trigger Forces Revisiting | Owner |
|---|---|---|---|
| — | — | — | — |

## Deviation Table (Fill During Execution)
| Planned Contract | Actual Implementation | Why |
|---|---|---|
| — | — | — |
```

## Rules

- **No JSON contract file**: there is no state machine to bootstrap and no receipt to register. The spec above plus the branch is the entire contract.
- **One verification target per milestone**: it must be a path that exists in the repo (test file, directory, or package) and must be executable via `dfs-cli run <target>`. A milestone whose target cannot be named is not ready for execution.
- **Scope is observed, not declared**: `git status` / `git diff` is the authoritative change set. The Deviation Table exists to explain drift to a human reviewer, not to authorize it.
- **Private until promotion**: write the spec to `.dfs/plans/<YYYY-MM-DD>-<slug>.md`, excluded via `.git/info/exclude`. Promote into tracked `docs/plans/` only on a feature branch with explicit user approval.
