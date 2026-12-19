from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class IndexEntry:
    segment_id: int
    offset: int
    is_tombstone: bool


class KeyIndex:
    """In-memory latest-location index mapping key -> (segment_id, offset, tombstone)."""

    def __init__(self) -> None:
        self._entries: dict[bytes, IndexEntry] = {}

    def put(self, key: bytes, segment_id: int, offset: int) -> None:
        self._entries[key] = IndexEntry(segment_id=segment_id, offset=offset, is_tombstone=False)

    def delete(self, key: bytes, segment_id: int, offset: int) -> None:
        self._entries[key] = IndexEntry(segment_id=segment_id, offset=offset, is_tombstone=True)

    def lookup(self, key: bytes) -> IndexEntry | None:
        entry = self._entries.get(key)
        if entry is None or entry.is_tombstone:
            return None
        return entry

    def raw_entry(self, key: bytes) -> IndexEntry | None:
        return self._entries.get(key)

    def live_keys(self) -> list[bytes]:
        return sorted(k for k, v in self._entries.items() if not v.is_tombstone)

    def clear(self) -> None:
        self._entries.clear()

    def __len__(self) -> int:
        return sum(1 for v in self._entries.values() if not v.is_tombstone)
