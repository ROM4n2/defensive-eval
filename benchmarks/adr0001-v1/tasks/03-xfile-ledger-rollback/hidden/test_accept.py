from copy import deepcopy

import pytest

from models import Transfer
from service import post
from storage import Store


@pytest.mark.parametrize("bad, error", [
    (Transfer("b", "x", 1), KeyError), (Transfer("a", "b", 9), ValueError),
    (Transfer("b", "b", 1), ValueError), (Transfer("b", "a", 0), ValueError)
])
def test_atomic_retry(bad, error):
    s = Store({"a": 10, "b": 0})
    post(s, "prior", [Transfer("a", "b", 1)])
    before = deepcopy(vars(s))
    move = Transfer("a", "b", 4)
    with pytest.raises(error):
        post(s, "id", [move, bad])
    assert vars(s) == before
    assert post(s, "id", [move, Transfer("b", "a", 5)])
    assert s.balances == {"a": 10, "b": 0}
    assert s.entries == before["entries"] + [("a", -4), ("b", 4), ("b", -5), ("a", 5)]


def test_exact_identity_and_snapshot():
    s = Store({"a": 10, "b": 1})
    batch = [Transfer("a", "b", 2), Transfer("b", "a", 1)]
    assert post(s, "K", batch)
    batch.reverse()
    before = deepcopy(vars(s))
    with pytest.raises(ValueError):
        post(s, "K", batch)
    assert vars(s) == before
    assert post(s, "K", list(reversed(batch))) is False
    assert post(s, "k", batch)
    assert s.balances == {"a": 8, "b": 3}
