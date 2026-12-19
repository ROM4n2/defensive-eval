from cache import Cache


def test_get_promotes_and_expires():
    now = [0]
    c = Cache(2, lambda: now[0])
    c.put("a", 0, 3)
    c.put("b", 1, 5)
    assert c.get("a") == 0
    c.put("c", 2, 4)
    assert c.get("b") is None
    now[0] = 3
    assert c.get("a") is None
    assert c.items() == [("c", 2)]
