import pytest

from schema import FieldSpec, Schema
from store import DocumentStore
from validator import ValidationError


def _v1_schema() -> Schema:
    return Schema(
        version=1,
        fields={
            "name": FieldSpec("str"),
            "email": FieldSpec("str"),
            "active": FieldSpec("bool"),
        },
        indexed_fields=frozenset({"email"}),
    )


def test_put_get_and_index_query():
    store = DocumentStore(_v1_schema())
    store.put("u1", {"name": "Alice", "email": "a@example.com", "active": True})
    assert store.get("u1") == {"name": "Alice", "email": "a@example.com", "active": True}
    assert store.query_by_index("email", "a@example.com") == ["u1"]


def test_put_rejects_invalid_document():
    store = DocumentStore(_v1_schema())
    with pytest.raises(ValidationError):
        store.put("bad", {"name": "Bob", "email": 123, "active": True})
    assert store.get("bad") is None


def test_delete_clears_secondary_index():
    store = DocumentStore(_v1_schema())
    store.put("u1", {"name": "Alice", "email": "a@example.com", "active": True})
    assert store.delete("u1") is True
    assert store.query_by_index("email", "a@example.com") == []


def test_snapshot_and_restore_isolate_mutations():
    store = DocumentStore(_v1_schema())
    store.put("u1", {"name": "Alice", "email": "a@example.com", "active": True})
    snap = store.snapshot()
    store.put("u2", {"name": "Bob", "email": "b@example.com", "active": False})
    store.restore(snap)
    assert store.keys() == ["u1"]
    assert store.query_by_index("email", "b@example.com") == []
