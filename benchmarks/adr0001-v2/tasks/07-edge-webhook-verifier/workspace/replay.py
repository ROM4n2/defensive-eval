from __future__ import annotations

from collections import OrderedDict


class ReplayGuard:
    """Tracks recently processed webhook signatures within a TTL window."""

    def __init__(self, ttl_seconds: float = 300.0, max_entries: int = 1000) -> None:
        if ttl_seconds <= 0:
            raise ValueError("ttl_seconds must be positive")
        if max_entries < 1:
            raise ValueError("max_entries must be >= 1")
        self.ttl_seconds = float(ttl_seconds)
        self.max_entries = max_entries
        self._seen: OrderedDict[tuple[str, str], float] = OrderedDict()

    def _evict_expired(self, now: float) -> None:
        cutoff = now - self.ttl_seconds
        expired = [key for key, ts in self._seen.items() if ts <= cutoff]
        for key in expired:
            del self._seen[key]

    def check_and_record(self, endpoint: str, delivery_id: str, now: float) -> bool:
        """Return True if fresh and recorded; False if duplicate replay."""
        key = ("global", delivery_id)
        if key in self._seen:
            return False
        self._seen[key] = now
        return True

    def contains(self, endpoint: str, delivery_id: str, now: float) -> bool:
        self._evict_expired(now)
        return (endpoint, delivery_id) in self._seen

    def purge_expired(self, now: float) -> int:
        before = len(self._seen)
        self._evict_expired(now)
        return before - len(self._seen)

    def snapshot_keys(self) -> list[tuple[str, str]]:
        return list(self._seen.keys())

    def clear(self) -> None:
        self._seen.clear()

    def __len__(self) -> int:
        return len(self._seen)
