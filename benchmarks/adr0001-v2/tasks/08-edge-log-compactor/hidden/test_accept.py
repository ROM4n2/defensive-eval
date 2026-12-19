import os

import pytest

import compactor
import segment
from compactor import LogStore
from crc import CorruptionError
from record import HEADER_SIZE, Record, encode_record
from segment import SegmentFile, segment_path


def test_torn_tail_recovers_and_truncates_active_segment(tmp_path):
    store = LogStore(tmp_path)
    store.put(b"a", b"alpha")
    store.put(b"b", b"beta")
    active = segment_path(tmp_path, store.active_segment_id)
    valid_size = active.stat().st_size

    # Append a partial torn record (incomplete payload).
    partial = encode_record(Record("put", b"torn", b"0123456789"))[:HEADER_SIZE + 3]
    with active.open("ab") as fh:
        fh.write(partial)

    reopened = LogStore(tmp_path)
    assert reopened.get(b"a") == b"alpha"
    assert reopened.get(b"b") == b"beta"
    assert reopened.get(b"torn") is None
    assert segment_path(tmp_path, reopened.active_segment_id).stat().st_size == valid_size

    # Subsequent appends remain readable after reopen.
    reopened.put(b"c", b"gamma")
    reopened2 = LogStore(tmp_path)
    assert reopened2.get(b"c") == b"gamma"


def test_mid_segment_crc_corruption_raises(tmp_path):
    store = LogStore(tmp_path)
    store.put(b"k1", b"value-one")
    store.put(b"k2", b"value-two")
    active = segment_path(tmp_path, store.active_segment_id)
    data = bytearray(active.read_bytes())
    # Flip a byte inside the first record's value (middle of segment).
    data[HEADER_SIZE + 4] ^= 0xFF
    active.write_bytes(data)

    with pytest.raises(CorruptionError):
        LogStore(tmp_path)


def test_partial_compaction_retains_tombstone_preventing_resurrection(tmp_path):
    store = LogStore(tmp_path)
    store.put(b"x", b"old-value")
    store.put(b"keep", b"alive")
    s1 = store.active_segment_id

    s2 = store.rotate()
    store.delete(b"x")
    store.put(b"y", b"new-y")

    s3 = store.rotate()
    store.put(b"y", b"final-y")

    # Compact only newer segments [s2, s3] while older s1 still holds b"x".
    store.compact([s2, s3])
    assert store.get(b"x") is None
    assert store.get(b"keep") == b"alive"
    assert store.get(b"y") == b"final-y"

    reopened = LogStore(tmp_path)
    assert reopened.get(b"x") is None
    assert reopened.get(b"keep") == b"alive"
    assert reopened.get(b"y") == b"final-y"

    # Now full compaction drops the tombstone and shrinks disk usage.
    before = reopened.total_bytes()
    reopened.compact()
    assert reopened.total_bytes() <= before
    assert reopened.get(b"x") is None
    assert reopened.get(b"keep") == b"alive"
    assert reopened.index.raw_entry(b"x") is None
    for sid in reopened.segment_ids():
        seg = SegmentFile(segment_path(tmp_path, sid), sid)
        assert all(meta.op != "delete" for meta in seg.iter_meta())


def test_partial_compaction_of_older_segments_preserves_newer_overwrite(tmp_path):
    store = LogStore(tmp_path)
    store.put(b"k", b"v1")
    store.put(b"keep", b"old")
    s1 = store.active_segment_id

    s2 = store.rotate()
    store.put(b"k", b"v2")

    store.rotate()
    store.put(b"k", b"v3")

    store.compact([s1, s2])
    reopened = LogStore(tmp_path)
    assert reopened.get(b"k") == b"v3"
    assert reopened.get(b"keep") == b"old"


def test_compaction_write_failure_preserves_original_segments(tmp_path, monkeypatch):
    store = LogStore(tmp_path)
    store.put(b"a", b"1")
    s1 = store.active_segment_id
    s2 = store.rotate()
    store.put(b"b", b"2")
    before_ids = store.segment_ids()

    def boom(*args, **kwargs):
        raise OSError("disk full")

    monkeypatch.setattr(os, "fsync", boom)
    for mod in (compactor, segment):
        if hasattr(mod, "fsync"):
            monkeypatch.setattr(mod, "fsync", boom)
    with pytest.raises(OSError, match="disk full"):
        store.compact([s1, s2])

    assert not list(tmp_path.glob("*.tmp"))
    assert store.segment_ids() == before_ids
    reopened = LogStore(tmp_path)
    assert reopened.get(b"a") == b"1"
    assert reopened.get(b"b") == b"2"
