from __future__ import annotations

from schema import Decision

CacheKey = tuple[str, str, str]  # (role, action, resource)


class DecisionCache:
    """Caches per-(role, action, resource) evaluation decisions."""

    def __init__(self, max_entries: int = 1024) -> None:
        if max_entries < 1:
            raise ValueError("max_entries must be >= 1")
        self._max_entries = max_entries
        self._entries: dict[CacheKey, Decision] = {}
        self.hits = 0
        self.misses = 0

    def get(self, role: str, action: str, resource: str) -> Decision | None:
        key = (role, action, resource)
        if key in self._entries:
            self.hits += 1
            return self._entries[key]
        self.misses += 1
        return None

    def put(self, role: str, action: str, resource: str, decision: Decision) -> None:
        key = (role, action, resource)
        if key not in self._entries and len(self._entries) >= self._max_entries:
            oldest = next(iter(self._entries))
            del self._entries[oldest]
        self._entries[key] = decision

    def invalidate_roles(self, roles: set[str]) -> int:
        to_remove = [k for k in self._entries if k[0] in roles]
        for key in to_remove:
            del self._entries[key]
        return len(to_remove)

    def clear(self) -> None:
        self._entries.clear()

    def __len__(self) -> int:
        return len(self._entries)
