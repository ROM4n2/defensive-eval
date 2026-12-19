---
name: dfs-ship
description: "Plan zero-downtime database schema migrations (Expand/Contract with a mandatory DDL self-audit), assess dependency upgrade breaking changes across intermediate versions, or execute semantic release checklists, changelogs, tagging, and post-release verification. NOT for feature architecture (use dfs-spec), general implementation planning (use dfs-plan), writing feature code (use dfs-exec), debugging bugs (use dfs-debug), code review (use dfs-review), or git hook and worktree governance (use dfs-repo)."
license: MIT
metadata:
  version: 4.2.0
  platforms: linux, macos, windows
  hermes:
    tags: [migration, ddl, zero-downtime, dependency-upgrade, release, semver, changelog]
    related_skills: [dfs-plan, dfs-exec, dfs-review, dfs-handoff]
    mcp_tools: [context7, fetch]
---

# DFS-SHIP: High-Risk Delivery (Migrations, Dependency Upgrades & Releases)

Execute irreversible or production-impacting delivery operations with explicit safety gates: zero-downtime database migrations, intermediate-hop dependency upgrades, and exact-commit semantic releases.

## [MUST] High-Risk Delivery Invariants

1. **Explicit Human Confirmation Gate**: Obtain explicit human approval before executing any DDL/migration, modifying package manifests or lockfiles, bumping version files, creating or deleting Git tags, publishing releases, or running `git push`.
2. **Zero-Lock Expand/Contract (Migrations)**: NEVER run destructive or lock-holding DDL on live production tables. Self-audit every migration against the 5 hazardous patterns below before writing the plan, and follow the 5-step Expand/Contract ladder ([references/migrate.md](references/migrate.md)).
3. **Verification-Before-Manifest (Upgrades)**: NEVER edit `package.json`, `go.mod`, `Cargo.toml`, `pyproject.toml`, or lockfiles before auditing **every** intermediate release across `[v_old..v_new]` via `context7`/`fetch` and mapping every breaking delta to physical `file:line` call sites or zero-hit grep proofs ([references/upgrade.md](references/upgrade.md)).
4. **Exact-Commit Pre-Flight & Post-Release Gate (Releases)**: Tag ONLY an exact verified commit with empty `git status --porcelain`, a green `dfs-cli check --mode ci`, and full unpiped green test/packaging receipts. A pushed tag is NOT a release — verify CI producer jobs, published assets, and release notes without blocking the session in a sleep loop ([references/release.md](references/release.md)).

### [MUST] 5-Pattern DDL Self-Audit (No CLI Linter Exists — You Are the Linter)

Verify all five against every migration file and record the verdict line-by-line in the migration plan. Any hit requires an Expand/Contract rewrite before approval:

| # | Hazardous Pattern | Why It Breaks Production |
|---|---|---|
| 1 | `ADD COLUMN ... NOT NULL` without a default | Full-table rewrite / metadata lock on MySQL, long `ACCESS EXCLUSIVE` hold on Postgres. |
| 2 | Synchronous `DROP COLUMN` | N-1 binaries still read the column and crash mid-rolling-upgrade. |
| 3 | Synchronous `RENAME COLUMN` | Old and new code disagree during the rollout window — a read/write cliff. |
| 4 | Non-concurrent index build (Postgres without `CONCURRENTLY`, MySQL without an online `ALGORITHM`/`LOCK=NONE` declaration) | Blocks writes for the whole build duration. |
| 5 | Direct `DROP TABLE` | Irreversible data loss with no rollback path. |

---

## Mode Routing

| Request Signal | Mode | Load Reference | Downstream Handoff |
|---|---|---|---|
| Schema change, DDL, backfill, column rename/drop, index build | **Migrate** (Expand/Contract + DDL self-audit) | [references/migrate.md](references/migrate.md) | `docs/migrations/YYYY-MM-DD-<name>.md` -> `dfs-review` (DBA seat) / `dfs-exec` |
| Bump library/runtime/framework version, major upgrade risk | **Upgrade** (Intermediate Hop Impact Analysis) | [references/upgrade.md](references/upgrade.md) | Impact report -> `dfs-plan` |
| Cut SemVer release, draft changelog, tag, verify release pipeline | **Release** (Pre-Flight -> Tag -> Post-Release) | [references/release.md](references/release.md) | `CHANGELOG.md`, annotated tag, release card |

---

## The 5-Step Expand/Contract Ladder (Never Deviate)

1. **Expand**: Add a nullable column (or benign constant default) and deploy application code that dual-writes both columns.
2. **Backfill**: Run chunked, idempotent, resumable batches that only fill empty targets (`WHERE new_col IS NULL`) — never overwrite existing values, never one-shot flags.
3. **Verify Parity, Then Switch Reads**: Prove `COUNT(*)` + checksum/sample parity between columns, then move reads to the new column while keeping dual writes.
4. **Stop Writing the Old Column**: Confirm no reader remains (grep + runtime telemetry) before the cutover completes.
5. **Contract**: Drop the legacy column/constraint only after a stabilization window and only once a verified PITR backup exists.

Throughout: **ban `SELECT *`** against altered tables (explicit column lists keep N-1 binaries alive), and never bundle a schema change with unrelated feature work.

---

## Delivery CLI Surface

- `dfs-cli check --mode ci` — authoritative pre-tag gate (hygiene, structure, map freshness, leak scan). Exit `0` allow / `1` block with `[BLOCK]` + `[NEXT]`.
- `dfs-cli run [target]` — full/targeted test receipt bound to the exact worktree tree hash; the pre-flight evidence for tagging.
- Changelog input comes from Git history, not a generator: `git log <last-tag>..HEAD --oneline` grouped by Conventional Commit type.

---

## [ANTI] Common Rationalizations & Anti-Patterns

| Rationalization | Real Hazard | Defensive Guard (MUST) |
|---|---|---|
| *"Table is small in dev; I'll run `ADD COLUMN NOT NULL` or `RENAME COLUMN` directly."* | Production metadata lock outages and immediate N-1 binary crashes. | Enforce the 5-step ladder and the 5-pattern DDL self-audit on every migration. |
| *"The DDL looks fine to me, so I'll skip the audit table."* | Hazard 2–4 are invisible to casual reading and only bite during rollout. | Record an explicit pass/fail line per hazard in `docs/migrations/...`. |
| *"I'll bump `package.json`/`go.mod` first and see what compiler errors appear."* | Runtime semantic shifts and silent behavior changes produce no compile error. | Map all `[v_old..v_new]` deltas to `file:line` or zero-hit grep before editing manifests. |
| *"There are minor uncommitted edits, or one flaky test failed, so I'll tag anyway."* | Tainted release binaries and escaped regressions. | Require empty `git status --porcelain` and `exit 0` on the exact tagged `HEAD`. |
| *"Rollback is obvious (just revert the commit), so I'll skip the rollback brief."* | Data moves, schema drops, and one-way mobile `versionCode` cannot be code-reverted. | Document all 4 rollback axes (artifact, data, schema, config/channel) explicitly. |
| *"Tagged it — or I'll sit in a 30-minute sleep loop polling CI."* | Orphan tags on red builds, or holding the user's session hostage. | Single non-blocking status check + Post-Release asset/notes verification gate. |

---

## Checkable Completion Criterion

- **Migrate**: Explicit confirmation obtained; all 5 DDL hazards audited with a recorded verdict; 5-step Expand/Contract plan with chunked backfill invariants, N-1 compatibility check, three-phase temporal regression, and rollback SQL written to `docs/migrations/YYYY-MM-DD-<name>.md`.
- **Upgrade**: Exact `(package, v_old, v_new, intermediate_releases)` audited; every `BC-xx` delta carries physical `file:line` pointers or zero-hit grep receipts; Hop Migration Ladder recorded before any manifest edit; handed off to `dfs-plan`.
- **Release**: Exact `HEAD` clean, `dfs-cli check --mode ci` green, and full test/build receipts quoted; curated changelog from `git log` + Known Limitations + 4-axis Rollback Brief finalized; explicit user confirmation obtained before tagging/pushing; exactly one non-blocking CI status check reported and published assets/release notes verified.
