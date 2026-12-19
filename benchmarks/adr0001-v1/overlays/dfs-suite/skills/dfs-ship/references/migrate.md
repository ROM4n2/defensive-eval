# Migrate Mode: Zero-Downtime Expand/Contract & Backfill Invariants (`references/migrate.md`)

Load this reference when `dfs-ship` is planning or auditing a database schema migration, index addition, or stored-data backfill.

---

## 1. The 4-Stage Migration Lifecycle

`Stage 1: Risk & Lock Assessment` -> `Stage 2: Expand/Contract Plan` -> `Stage 3: N-1 Compatibility & Temporal Tests` -> `Stage 4: DDL Self-Audit & Review`

### Stage 1: Scale & Lock Assessment
1. Query table scale (`table_rows`, `data_length`, `index_length` via `information_schema.tables` or engine equivalent).
2. Enforce non-blocking DDL algorithms:
   - **MySQL 8.0+**: Prefer `ALGORITHM=INSTANT`, fallback `ALGORITHM=INPLACE, LOCK=NONE`. Reject `LOCK=SHARED` / `LOCK=EXCLUSIVE` on active tables.
   - **PostgreSQL**: Use `CREATE INDEX CONCURRENTLY` and nullable `ADD COLUMN ... NULL`.

### Stage 2: The 5-Step Expand/Contract Ladder
1. **Phase 1 — Expand**: Add backward-compatible nullable column (or benign constant default); deploy dual-writing application code.
2. **Phase 2 — Backfill**: Run chunked asynchronous backfill (e.g., `1000` rows/batch with sleep pacing) obeying all six Stored-Data Backfill Invariants (§2).
3. **Phase 3 — Read Switch**: Verify parity (`COUNT(*)` + checksum/sample diff), then switch reads to the new column while keeping dual writes.
4. **Phase 4 — Write Cutover**: Stop writing to the legacy column.
5. **Phase 5 — Contract**: Drop legacy column/constraint only after stabilization monitoring (and confirm PITR backup exists).

### Stage 3: Backward Compatibility & Three-Phase Temporal Regression
1. Grep codebase for wildcard `SELECT *` targeting the altered table; replace with explicit column lists so N-1 running binaries never break on column count changes.
2. **Three-Phase Temporal Regression Suite (MUST)**:
   - **Phase A — Fresh Empty DB**: Schema initializes cleanly and new writes populate all fields.
   - **Phase B — Interrupted / Partial Re-Run**: Seed mixed legacy rows (some populated, some `NULL`), execute migration/backfill **twice**, and assert: all recoverable `NULL` rows populate; already-populated rows remain untouched (zero double-writes); unrecoverable rows stay honest `NULL`.
   - **Phase C — Legacy N-1 Snapshot Restore**: Load an N-1 backup fixture and confirm startup/migration heals it cleanly without manual flag resets.

### Stage 4: Mandatory 5-Pattern DDL Self-Audit & Approval

There is no DDL linter to run — **you are the linter**. Read every statement in the migration file and record an explicit pass/fail verdict for all five patterns in the plan document. Any hit forces an Expand/Contract rewrite before approval:

| # | Hazardous Pattern | Verdict Rule | Production Failure Mode |
|---|---|---|---|
| 1 | `ADD COLUMN ... NOT NULL` without a default | FAIL -> add the column nullable (or with a benign constant default) first | Full-table rewrite; MySQL metadata lock / Postgres long `ACCESS EXCLUSIVE` hold |
| 2 | Synchronous `DROP COLUMN` | FAIL -> defer to the Contract phase after N-1 is fully drained | N-1 binaries still read the column and crash mid-rolling-upgrade |
| 3 | Synchronous `RENAME COLUMN` | FAIL -> add-new + dual-write + backfill + cut over | Old and new code disagree during the rollout window (read/write cliff) |
| 4 | Non-concurrent index build (Postgres without `CONCURRENTLY`; MySQL without `ALGORITHM=INPLACE, LOCK=NONE`) | FAIL -> rewrite with the online/concurrent form | Blocks writes for the entire build duration |
| 5 | Direct `DROP TABLE` | FAIL -> archive/rename first, drop only after a verified PITR backup | Irreversible data loss with no rollback path |

Write the plan to `docs/migrations/YYYY-MM-DD-<name>.md` with the audit table filled in, then obtain DBA review (`dfs-review` multi-domain seats if cross-layer) plus explicit human confirmation before execution.

---

## 2. Six Stored-Data Backfill Invariants & Reconciliation Rules (MUST)

Shipping new write-path code does not heal historical rows on disk. Enforce all six invariants:
1. **Read-Time Derivation First**: Prefer cheap deterministic read-time projection over mutating millions of historical rows.
2. **Monotonic Capability Predicate (Never One-Shot Flags)**: Gate on `WHERE target_col IS NULL` (or `watermark < target_id`) AND required source inputs present — NEVER on `SELECT COUNT(*) > 0` or a boolean `backfill_v1_done` flag (a partial crash after 1 row would permanently strand the rest).
3. **Additive & Fill-Empty-Only**: Populate only empty/null targets; never overwrite existing non-empty production values on re-run.
4. **No Cross-Semantic Source Mixing**: Never copy a similarly named column from another semantic domain (e.g., `updated_at` for missing `published_at`) just to eliminate `NULL`.
5. **Honest `NULL` on Miss**: Leave genuinely unrecoverable historical fields `NULL`; fabricated defaults poison downstream analytics.
6. **Checkpoint Dimension `>=` Work-Set Dimension**: Never advance a scalar cursor (`max(row_id)`) before grouped/composite summary dimensions (`(row_id, category)`) complete.
- **Atomic Metadata**: Commit DDL and schema-version table updates in one transaction (where engine supports transactional DDL) or pair idempotent `IF NOT EXISTS` with capability checks.

---

## 3. Compact Migration Plan Schema (`docs/migrations/YYYY-MM-DD-<name>.md`)

```markdown
# Database Migration Plan: [Migration Name]

> **Engine**: [MySQL 8.0+ / PostgreSQL 15+ / SQLite 3] | **Tool**: [migrate / alembic / raw SQL]
> **Table Volume**: [~X rows / ~Y GB] | **DDL Self-Audit**: [5/5 cleared — list each verdict below]

## 0. 5-Pattern DDL Self-Audit
| # | Pattern | Found? | Evidence / Rewrite |
|---|---|---|---|
| 1 | `ADD COLUMN ... NOT NULL` without default | no | — |
| 2 | Synchronous `DROP COLUMN` | no | — |
| 3 | Synchronous `RENAME COLUMN` | no | — |
| 4 | Non-concurrent index build | no | — |
| 5 | Direct `DROP TABLE` | no | — |

## 1. Lock & Risk Assessment
- **Algorithm / Lock**: [`ALGORITHM=INPLACE, LOCK=NONE` / `CONCURRENTLY`]
- **Replication Lag Mitigation**: [Batch size 1000, sleep 50 ms]
- **N-1 Binary Compatibility**: [`SELECT *` audited; zero breaking reads]

## 2. 5-Step Expand/Contract Plan
- **Phase 1 (Expand)**: `ALTER TABLE ... ADD COLUMN ... NULL;` + dual-write deploy.
- **Phase 2 (Backfill)**: `UPDATE ... SET new_col = ... WHERE new_col IS NULL AND id BETWEEN ? AND ?;`
- **Phase 3 (Read Switch)**: Parity check -> read new column (dual-write kept).
- **Phase 4 (Write Cutover)**: Write new column only.
- **Phase 5 (Contract)**: `ALTER TABLE ... DROP COLUMN old_col;` after stabilization window.

## 3. Verification & Rollback SQL
- **Three-Phase Temporal Suite**: [Fresh DB / Double-run partial / N-1 restore test commands]
- **Phase 1–2 Rollback**: Revert dual-write deploy; `ALTER TABLE ... DROP COLUMN new_col;`
- **Phase 3–4 Rollback**: Flip read feature flag back to legacy column.
- **Phase 5 Rollback**: Restore from verified PITR snapshot.
```

---

## 4. Migration Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"Backfill all 10M rows in a single off-peak `UPDATE`."* | Table locks, undo-log exhaustion, and replica lag spikes. | Chunk backfill (`~1000` rows/batch) with pacing and `WHERE target IS NULL`. |
| *"Rollback SQL is unnecessary for adding a nullable column."* | Irreversible drift when an emergency revert is needed. | Include deterministic rollback SQL for every migration phase. |
