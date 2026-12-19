# Repo-Local MADR Template (`templates/adr-template.md`)

Use the repo's established ADR directory and naming/index convention if one already exists (e.g., `docs/decisions/`), defaulting to `{repo_root}/docs/adr/NNNN-{kebab-case-title}.md` and `docs/adr/README.md` only when none exists.
Always scan the active ADR directory on disk for existing numbered ADRs (e.g., `[0-9]{4}-*.md`) to compute the next sequential `NNNN` — never guess from memory.

```markdown
---
title: "ADR-{NNNN}: {Decision Title}"
date: {YYYY-MM-DD}
status: proposed | accepted | superseded
decision-makers: {Team / Owner}
---

# ADR-{NNNN}: {Decision Title}

## 1. Context and Problem Statement
{Engineering context, active constraints, and why a decision is required now.}

## 2. Decision Drivers
- {Driver 1: e.g. Maximize read throughput under concurrent workers}
- {Driver 2: e.g. Zero external daemon dependencies for embedded desktop use}
- {Driver 3: e.g. Prevent write-lock starvation}

## 3. Considered Options
- **Option 1: {Title}** — {Brief description}
  - **Pros**: {Key advantages}
  - **Cons**: {Key drawbacks}
- **Option 2: {Title}** — {Brief description}
  - **Pros**: {Key advantages}
  - **Cons**: {Key drawbacks}

## 4. Decision Outcome
Chosen **Option {X}**, because {first-principles rationale justifying the trade-off}.

## 5. Consequences and Trade-offs
- **Positive**: {What becomes simpler, faster, or safer}
- **Negative**: {What becomes more complex or costly, and how it is mitigated}
- **Compliance Guardrail**: {Automated test, linter, or mechanical gate enforcing this decision}
```

---

## Mandatory Quality Checks & Worked Example

- At least **2 distinct options** documented (including >= 1 discarded alternative with concrete drawbacks).
- At least **1 negative consequence** and **1 compliance guardrail** stated (no "purely beneficial" ADRs).
- **Worked example**: `docs/adr/0004-sqlite-wal-concurrency.md`
  - Context: Worker goroutines read while a single writer commits; `journal_mode=DELETE` serialized access and produced `SQLITE_BUSY`.
  - Options: Option 1 WAL mode (pros: concurrent readers; cons: `-wal`/`-shm` sidecar files) vs Option 2 single serialized connection (pros: no sidecar files; cons: throughput collapses).
  - Outcome: Chosen Option 1; mitigated sidecar files via checkpoint on close; enforced via `PRAGMA journal_mode` assertion in unit tests.
