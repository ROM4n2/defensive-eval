from concurrent.futures import ThreadPoolExecutor

import pytest

from limiter import Limiter


def test_fractional_credit():
    now = [0]
    limit = Limiter(5, 2, lambda: now[0])
    assert limit.acquire("a", tokens=4) is True
    now[0] = 0.25
    assert limit.acquire("a", 2) is False
    assert limit.retry_after("a", 3) == pytest.approx(0.75)
    assert limit.retry_after("a") == 0
    assert limit.allow("a")
    assert limit.retry_after("a") == pytest.approx(0.25)
    now[0] = 50
    assert limit.acquire("a", 5)
    assert not limit.acquire("a")


def test_reset_and_validation():
    limit = Limiter(2, 1, lambda: 0)
    for op in (limit.acquire, limit.retry_after):
        for bad in (0, -1, 3, 1.5, True):
            with pytest.raises(ValueError):
                op("a", bad)
    assert limit.acquire("a", 2) and limit.acquire("b", 2)
    limit.reset("a")
    assert limit.acquire("a", 2)
    assert not limit.allow("b")


def test_concurrent_budget():
    limit = Limiter(30, 1, lambda: 0)
    with ThreadPoolExecutor(12) as pool:
        assert sum(pool.map(lambda _: limit.acquire("k", 3), range(100))) == 10
