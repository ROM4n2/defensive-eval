from __future__ import annotations

import os
from pathlib import Path

from index import KeyIndex
from record import Record, encode_record
from segment import SegmentFile, list_segment_ids, segment_path


class LogStore:
    """Multi-segment append-only WAL KV store with recovery and compaction."""

    def __init__(self, directory: str | Path) -> None:
        self.directory = Path(directory)
        self.directory.mkdir(parents=True, exist_ok=True)
        self.index = KeyIndex()
        self._segments: dict[int, SegmentFile] = {}
        self._active_id = 1
        self.recover()

    @property
    def active_segment_id(self) -> int:
        return self._active_id

    def segment_ids(self) -> list[int]:
        return sorted(self._segments)

    def total_bytes(self) -> int:
        return sum(seg.size_bytes() for seg in self._segments.values())

    def recover(self) -> None:
        self.index.clear()
        self._segments.clear()
        seg_ids = list_segment_ids(self.directory)
        if not seg_ids:
            seg = SegmentFile(segment_path(self.directory, 1), 1)
            seg.path.touch()
            self._segments[1] = seg
            self._active_id = 1
            return
        self._active_id = seg_ids[-1]
        for seg_id in seg_ids:
            seg = SegmentFile(segment_path(self.directory, seg_id), seg_id)
            self._segments[seg_id] = seg
            is_active = seg_id == self._active_id
            for meta in seg.iter_meta(allow_torn_tail=is_active):
                if meta.op == "put":
                    self.index.put(meta.key, seg_id, meta.offset)
                else:
                    self.index.delete(meta.key, seg_id, meta.offset)

    def put(self, key: bytes, value: bytes) -> None:
        seg = self._segments[self._active_id]
        offset = seg.append(Record(op="put", key=key, value=value))
        self.index.put(key, self._active_id, offset)

    def delete(self, key: bytes) -> None:
        seg = self._segments[self._active_id]
        offset = seg.append(Record(op="delete", key=key))
        self.index.delete(key, self._active_id, offset)

    def get(self, key: bytes) -> bytes | None:
        entry = self.index.lookup(key)
        if entry is None:
            return None
        rec = self._segments[entry.segment_id].read_at(entry.offset)
        return rec.value

    def rotate(self) -> int:
        next_id = self._active_id + 1
        seg = SegmentFile(segment_path(self.directory, next_id), next_id)
        seg.path.touch()
        self._segments[next_id] = seg
        self._active_id = next_id
        return next_id

    def compact(self, segment_ids: list[int] | None = None) -> int:
        """Compact the selected segments (or all segments) into a single new segment."""
        target_ids = sorted(segment_ids) if segment_ids is not None else self.segment_ids()
        if not target_ids:
            return 0
        for sid in target_ids:
            if sid not in self._segments:
                raise ValueError(f"unknown segment id: {sid}")

        # Collect latest records from target segments.
        latest_values: dict[bytes, bytes] = {}
        for sid in target_ids:
            seg = self._segments[sid]
            for meta in seg.iter_meta(allow_torn_tail=False):
                if meta.op == "put":
                    rec = seg.read_at(meta.offset)
                    latest_values[meta.key] = rec.value
                else:
                    latest_values.pop(meta.key, None)

        out_id = max(self._segments) + 1
        out_path = segment_path(self.directory, out_id)

        # Remove old target segments first, then write new segment.
        for sid in target_ids:
            self._segments[sid].delete()
            del self._segments[sid]

        with out_path.open("wb") as fh:
            for key, value in sorted(latest_values.items()):
                fh.write(encode_record(Record(op="put", key=key, value=value)))
            fh.flush()
            os.fsync(fh.fileno())

        self.recover()
        return out_id
