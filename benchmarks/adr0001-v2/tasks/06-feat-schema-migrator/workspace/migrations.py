from __future__ import annotations

from collections import deque
from collections.abc import Callable
from dataclasses import dataclass
from typing import Any

TransformFn = Callable[[dict[str, Any]], dict[str, Any]]


class MigrationError(RuntimeError):
    """Raised when a migration path is missing or fails validation/execution."""


@dataclass(frozen=True)
class MigrationStep:
    """Single directed migration transform between adjacent schema versions."""

    from_version: int
    to_version: int
    up: TransformFn
    down: TransformFn | None = None


@dataclass(frozen=True)
class MigrationPlan:
    """Dry-run summary returned by DocumentStore.plan_migration()."""

    from_version: int
    to_version: int
    steps: tuple[tuple[int, int], ...]
    record_count: int
    valid: bool
    errors: tuple[str, ...]


@dataclass(frozen=True)
class MigrationReport:
    """Execution summary returned by DocumentStore.migrate_to()."""

    from_version: int
    to_version: int
    steps: tuple[tuple[int, int], ...]
    migrated_count: int


class MigrationRegistry:
    """Tracks registered forward/backward migration steps and resolves shortest paths."""

    def __init__(self) -> None:
        self._edges: dict[tuple[int, int], TransformFn] = {}

    def register(
        self,
        from_version: int,
        to_version: int,
        up: TransformFn,
        down: TransformFn | None = None,
    ) -> None:
        if from_version == to_version:
            raise ValueError("migration versions must differ")
        self._edges[(from_version, to_version)] = up
        if down is not None:
            self._edges[(to_version, from_version)] = down

    def find_path(self, start: int, target: int) -> list[tuple[int, int, TransformFn]]:
        if start == target:
            return []
        adjacency: dict[int, list[int]] = {}
        for src, dst in self._edges:
            adjacency.setdefault(src, []).append(dst)
        queue: deque[tuple[int, list[tuple[int, int]]]] = deque([(start, [])])
        seen: set[int] = {start}
        while queue:
            node, path = queue.popleft()
            for nxt in sorted(adjacency.get(node, ())):
                if nxt in seen:
                    continue
                new_path = [*path, (node, nxt)]
                if nxt == target:
                    return [(s, d, self._edges[(s, d)]) for s, d in new_path]
                seen.add(nxt)
                queue.append((nxt, new_path))
        raise MigrationError(f"no migration path from v{start} to v{target}")
