from models import Transfer
from service import post
from storage import Store


def test_double_entry():
    store = Store({"a": 10, "b": 0})
    batch = [Transfer("a", "b", 4)]
    assert post(store, "order", batch) is True
    assert post(store, "order", batch) is False
    assert store.balances == {"a": 6, "b": 4}
    assert store.entries == [("a", -4), ("b", 4)]
