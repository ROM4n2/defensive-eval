import pytest

from migrations import MigrationError
from schema import FieldSpec, Schema
from store import DocumentStore


def _build_store() -> DocumentStore:
    v1 = Schema(1, {"name": FieldSpec("str"), "email": FieldSpec("str")}, indexed_fields=frozenset({"email"}))
    v2 = Schema(
        2,
        {"full_name": FieldSpec("str"), "email": FieldSpec("str"), "domain": FieldSpec("str")},
        indexed_fields=frozenset({"domain"}),
    )
    v3 = Schema(
        3,
        {
            "full_name": FieldSpec("str"),
            "email": FieldSpec("str"),
            "domain": FieldSpec("str"),
            "tier": FieldSpec("str"),
        },
        indexed_fields=frozenset({"domain", "tier"}),
    )
    store = DocumentStore(v1)
    store.register_schema(v2)
    store.register_schema(v3)
    store.register_migration(
        1, 2,
        up=lambda d: {"full_name": d["name"], "email": d["email"], "domain": d["email"].split("@")[1]},
        down=lambda d: {"name": d["full_name"], "email": d["email"]},
    )
    store.register_migration(
        2, 3,
        up=lambda d: {**d, "tier": "free"},
        down=lambda d: {k: v for k, v in d.items() if k != "tier"},
    )
    return store


def test_multihop_upgrade_and_downgrade_sync_indexes():
    store = _build_store()
    store.put("u1", {"name": "Alice", "email": "alice@acme.test"})
    store.put("u2", {"name": "Bob", "email": "bob@acme.test"})

    rep = store.migrate_to(3)
    assert rep.from_version == 1 and rep.to_version == 3
    assert rep.steps == ((1, 2), (2, 3))
    assert rep.migrated_count == 2
    assert store.version == 3
    assert store.query_by_index("domain", "acme.test") == ["u1", "u2"]
    assert store.query_by_index("tier", "free") == ["u1", "u2"]
    with pytest.raises(KeyError):
        store.query_by_index("email", "alice@acme.test")

    down_rep = store.migrate_to(1)
    assert down_rep.steps == ((3, 2), (2, 1))
    assert store.version == 1
    assert store.get("u1") == {"name": "Alice", "email": "alice@acme.test"}
    assert store.query_by_index("email", "alice@acme.test") == ["u1"]


def test_plan_migration_is_dry_run_and_reports_errors():
    store = _build_store()
    store.put("u1", {"name": "Alice", "email": "not-an-email"})
    plan = store.plan_migration(2)
    assert plan.valid is False
    assert len(plan.errors) == 1
    assert store.version == 1
    assert store.get("u1") == {"name": "Alice", "email": "not-an-email"}
    assert store.query_by_index("email", "not-an-email") == ["u1"]


def test_mid_batch_failure_rolls_back_data_indexes_and_version():
    store = _build_store()
    store.put("u1", {"name": "Alice", "email": "alice@good.test"})
    store.put("u2", {"name": "Bad", "email": "broken-no-at"})
    store.put("u3", {"name": "Carol", "email": "carol@good.test"})

    with pytest.raises(MigrationError):
        store.migrate_to(2)

    assert store.version == 1
    assert store.get("u1") == {"name": "Alice", "email": "alice@good.test"}
    assert store.get("u2") == {"name": "Bad", "email": "broken-no-at"}
    assert store.get("u3") == {"name": "Carol", "email": "carol@good.test"}
    assert store.query_by_index("email", "alice@good.test") == ["u1"]
    with pytest.raises(KeyError):
        store.query_by_index("domain", "good.test")


def test_validation_failure_on_target_schema_rolls_back():
    v1 = Schema(1, {"val": FieldSpec("str")})
    v2 = Schema(2, {"val": FieldSpec("int")})
    store = DocumentStore(v1)
    store.register_schema(v2)
    store.register_migration(1, 2, up=lambda d: {"val": d["val"]})  # wrong type
    store.put("k1", {"val": "oops"})
    with pytest.raises(MigrationError):
        store.migrate_to(2)
    assert store.version == 1
    assert store.get("k1") == {"val": "oops"}
