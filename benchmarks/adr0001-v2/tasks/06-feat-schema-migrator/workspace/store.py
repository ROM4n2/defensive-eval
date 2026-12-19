from __future__ import annotations

from copy import deepcopy
from typing import Any

from migrations import MigrationError, MigrationPlan, MigrationRegistry, MigrationReport, TransformFn
from schema import Schema
from snapshot import StoreSnapshot, build_indexes, capture_snapshot
from validator import require_valid, validate_document


class DocumentStore:
    """Schema-validated document KV store with secondary indexes and snapshots."""

    def __init__(self, initial_schema: Schema) -> None:
        self._schemas: dict[int, Schema] = {initial_schema.version: initial_schema}
        self._version = initial_schema.version
        self._records: dict[str, dict[str, Any]] = {}
        self._indexes: dict[str, dict[Any, set[str]]] = {f: {} for f in initial_schema.indexed_fields}
        self._migrations = MigrationRegistry()

    @property
    def version(self) -> int:
        return self._version

    @property
    def current_schema(self) -> Schema:
        return self._schemas[self._version]

    def register_schema(self, schema: Schema) -> None:
        self._schemas[schema.version] = schema

    def register_migration(
        self,
        from_version: int,
        to_version: int,
        up: TransformFn,
        down: TransformFn | None = None,
    ) -> None:
        self._migrations.register(from_version, to_version, up, down)

    def _index_add(self, key: str, doc: dict[str, Any]) -> None:
        for field in self.current_schema.indexed_fields:
            if field in doc and doc[field] is not None:
                self._indexes.setdefault(field, {}).setdefault(doc[field], set()).add(key)

    def _index_remove(self, key: str, doc: dict[str, Any]) -> None:
        for field in self.current_schema.indexed_fields:
            if field in doc and doc[field] is not None:
                bucket = self._indexes.get(field, {}).get(doc[field])
                if bucket is not None:
                    bucket.discard(key)
                    if not bucket:
                        del self._indexes[field][doc[field]]

    def put(self, key: str, doc: dict[str, Any]) -> None:
        cloned = deepcopy(doc)
        require_valid(cloned, self.current_schema, key=key)
        if key in self._records:
            self._index_remove(key, self._records[key])
        self._records[key] = cloned
        self._index_add(key, cloned)

    def get(self, key: str) -> dict[str, Any] | None:
        doc = self._records.get(key)
        return deepcopy(doc) if doc is not None else None

    def delete(self, key: str) -> bool:
        doc = self._records.pop(key, None)
        if doc is None:
            return False
        self._index_remove(key, doc)
        return True

    def keys(self) -> list[str]:
        return sorted(self._records)

    def query_by_index(self, field: str, value: Any) -> list[str]:
        if field not in self.current_schema.indexed_fields:
            raise KeyError(f"field is not indexed in v{self._version}: {field}")
        return sorted(self._indexes.get(field, {}).get(value, set()))

    def snapshot(self) -> StoreSnapshot:
        return capture_snapshot(self._version, self._records, self._indexes)

    def restore(self, snap: StoreSnapshot) -> None:
        if snap.version not in self._schemas:
            raise ValueError(f"unknown schema version in snapshot: v{snap.version}")
        self._version = snap.version
        self._records = deepcopy(snap.records)
        self._indexes = deepcopy(snap.indexes)
