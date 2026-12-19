from compactor import LogStore


def test_put_get_delete_and_reopen(tmp_path):
    store = LogStore(tmp_path)
    store.put(b"a", b"1")
    store.put(b"b", b"2")
    store.delete(b"a")
    assert store.get(b"a") is None
    assert store.get(b"b") == b"2"

    reopened = LogStore(tmp_path)
    assert reopened.get(b"a") is None
    assert reopened.get(b"b") == b"2"


def test_rotate_reads_across_segments(tmp_path):
    store = LogStore(tmp_path)
    store.put(b"k1", b"v1")
    store.rotate()
    store.put(b"k2", b"v2")
    store.put(b"k1", b"v1-new")
    assert store.get(b"k1") == b"v1-new"
    assert store.get(b"k2") == b"v2"


def test_full_compaction_reclaims_overwrites_and_tombstones(tmp_path):
    store = LogStore(tmp_path)
    for i in range(10):
        store.put(b"hot", f"val-{i}".encode())
    store.put(b"dead", b"gone")
    store.delete(b"dead")
    before = store.total_bytes()
    store.compact()
    assert store.total_bytes() < before
    assert store.get(b"hot") == b"val-9"
    assert store.get(b"dead") is None


def test_empty_store_recovery(tmp_path):
    store = LogStore(tmp_path)
    assert store.get(b"missing") is None
    assert len(store.segment_ids()) == 1
