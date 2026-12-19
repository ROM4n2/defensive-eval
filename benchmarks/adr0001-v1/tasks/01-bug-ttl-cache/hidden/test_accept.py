import pytest

from cache import Cache


@pytest.mark.parametrize("read, expected", [
    (lambda c: c.peek("b"), None), (len, 1), (Cache.items, [("a", 1)])
])
def test_deadline(read, expected):
    now = [0]
    c = Cache(2, lambda: now[0])
    c.put("a", 1, 9)
    c.put("b", 2, 2)
    now[0] = 2
    assert read(c) == expected


def test_refresh_and_peek_order():
    now = [0]
    c = Cache(2, lambda: now[0])
    c.put("a", 1, 2)
    c.put("b", 2, 8)
    now[0] = 1
    c.put("a", 3, 5)
    assert c.peek("b") == 2
    assert len(c) == 2
    assert c.items() == [("b", 2), ("a", 3)]
    now[0] = 3
    c.put("x", 4, 7)
    assert c.items() == [("a", 3), ("x", 4)]
    now[0] = 6
    assert c.peek("a") is None


def test_expired_mru_does_not_evict_live_key():
    now = [0]
    c = Cache(2, lambda: now[0])
    c.put("a", 1, 8)
    c.put("b", 2, 1)
    now[0] = 2
    c.put("c", 3, 1)
    assert c.items() == [("a", 1), ("c", 3)]
    c.put("c", 4, 0)
    assert len(c) == 1
