import pytest

from models import Task
from scheduler import run


def test_chain():
    log = []
    tasks = {"end": Task(lambda: log.append(2), ("start",)),
             "start": Task(lambda: log.append(1))}
    assert run(tasks) == {"start": None, "end": None}
    assert log == [1, 2]
    assert run({}) == {}


def test_cycle():
    with pytest.raises(ValueError):
        run({"x": Task(int, ("x",))})
