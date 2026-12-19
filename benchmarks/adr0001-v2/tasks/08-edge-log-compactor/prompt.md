Three durability and correctness defects were found in the multi-segment WAL
store (`LogStore`):

1. Recovery on the active segment silently ignores a corrupted CRC record in the
   **middle** of the segment instead of raising `CorruptionError`.
2. Partial compaction (calling `compact(segment_ids)` on newer segments while
   older segments remain on disk) drops tombstones, causing previously deleted
   keys from older segments to **resurrect** on read or reopen.
3. `compact()` deletes old segments before finishing and atomically installing
   the new compacted segment (causing data loss if writing fails mid-way), and
   buffers all live values in memory instead of streaming records by offset.

Repair `segment.py` and `compactor.py` without breaking existing public APIs.

Required invariants:
- **Recovery (`LogStore.recover` / `SegmentFile.iter_meta`)**:
  - A truncated/partial trailing record (incomplete header or incomplete
    payload at EOF) in the **active (newest)** segment must be ignored AND
    truncated cleanly on disk (so subsequent appends start at a valid boundary).
  - A CRC mismatch in the **middle** of ANY segment (including the active
    segment when complete bytes follow or a complete record fails CRC inside
    the segment body) and ANY truncation in a sealed (non-active) segment must
    raise `CorruptionError`.
- **Compaction tombstone retention**:
  - Tombstones (`op == "delete"`) may only be dropped when **no older
    uncompacted segment** (`sid < min(target_ids)`) remains on disk.
  - During partial compaction where older segments still exist, latest
    tombstones from the compacted range MUST be written into the compacted
    segment so deleted keys do not resurrect on read or reopen.
- **Atomic swap & streaming compaction**:
  - Write the compacted output to a temporary file first, flush + `fsync`, then
    atomically replace/install the new segment file (e.g. `os.replace`) **before**
    deleting any old segments. If writing fails mid-compaction, remove the temp
    file and leave all original segments and live data intact.
  - Stream records during compaction by tracking metadata offsets (`RecordMeta`)
    and reading one record value at a time from disk rather than caching all
    values in memory at once.
  - Output segment IDs must stay ordered consistently with the compacted range
    (for partial compaction of newer segments, the compacted segment must remain
    newer than any untouched older segment; for partial compaction of older
    segments, it must stay older than any untouched newer segment!).
