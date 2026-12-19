Extend `DocumentStore` with multi-step forward/backward schema migrations,
dry-run planning, atomic rollback, and secondary index synchronization.
Preserve all existing CRUD, `query_by_index`, `snapshot`, and `restore` APIs.

Add these two methods to `DocumentStore` (reusing `MigrationPlan`,
`MigrationReport`, `MigrationError`, `MigrationRegistry`, `capture_snapshot`,
`build_indexes`, and `validate_document` already present in the codebase):

- `plan_migration(target_version: int) -> MigrationPlan`:
  - Raise `MigrationError` if `target_version` is not a registered schema or no
    migration path exists from `self.version` to `target_version`.
  - Compute the ordered migration path via `self._migrations.find_path(...)`.
  - Execute the step transforms on **deep copies** of all records and validate
    each resulting document against the target schema (capturing transform
    exceptions or validation messages in `errors`).
  - Do **NOT** mutate `self._records`, `self._indexes`, or `self._version`.
  - Return `MigrationPlan(from_version, to_version, steps, record_count, valid, errors)`
    where `steps` is a tuple of `(src, dst)` pairs and `valid` is `not errors`.
- `migrate_to(target_version: int) -> MigrationReport`:
  - Raise `MigrationError` if `target_version` is not a registered schema or no
    migration path exists.
  - Execute atomically: capture a snapshot before mutating anything. Apply the
    ordered step transforms across every record and validate every resulting
    document against the target schema.
  - If ANY transform raises or ANY record fails target-schema validation,
    restore the store completely (exact pre-migration records, secondary indexes,
    and `version`) and raise `MigrationError`.
  - On success, swap in the migrated records, set `self._version = target_version`,
    rebuild secondary indexes for the target schema's `indexed_fields` (so
    newly indexed/transformed fields are queryable and dropped index fields raise
    `KeyError`), and return `MigrationReport(from_version, to_version, steps, migrated_count)`.
