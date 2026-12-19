from __future__ import annotations

from copy import deepcopy
from dataclasses import dataclass
from typing import Any


@dataclass(frozen=True)
class StoreSnapshot:
    """Immutable deep-copy snapshot of document records, indexes, and schema version."""

    version: int
    records: dict[str, dict[str, Any]]
    indexes: dict[str, dict[Any, set[str]]]


def capture_snapshot(
    version: int,
    records: dict[str, dict[str, Any]],
    indexes: dict[str, dict[Any, set[str]]],
) -> StoreSnapshot:
    return StoreSnapshot(
        version=version,
        records=deepcopy(records),
        indexes=deepcopy(indexes),
    )


def build_indexes(
    records: dict[str, dict[str, Any]],
    indexed_fields: frozenset[str],
) -> dict[str, dict[Any, set[str]]]:
    rebuilt: dict[str, dict[Any, set[str]]] = {field: {} for field in indexed_fields}
    for key, doc in records.items():
        for field in indexed_fields:
            if field in doc and doc[field] is not None:
                rebuilt[field].setdefault(doc[field], set()).add(key)
    return rebuilt
