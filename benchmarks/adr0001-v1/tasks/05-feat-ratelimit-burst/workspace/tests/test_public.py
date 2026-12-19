from limiter import Limiter


def test_allow():
    now = [0]
    limit = Limiter(1, 2, lambda: now[0])
    assert limit.allow("a")
    assert not limit.allow("a")
    assert limit.allow("b")
    now[0] = 0.5
    assert limit.allow("a")
