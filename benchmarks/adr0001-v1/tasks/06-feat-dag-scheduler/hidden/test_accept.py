from threading import Barrier, Lock

import pytest

from models import Task
from scheduler import run


def test_order_and_bound():
    log = []
    tasks = {k: Task(lambda k=k: log.append(k)) for k in "zba"}
    with pytest.raises(ValueError):
        run(tasks, max_concurrency=0)
    run(tasks)
    assert log == list("abz")


def test_parallel_waves():
    barrier = Barrier(2, timeout=3)
    lock = Lock()
    active = peak = 0
    done = []

    def work():
        nonlocal active, peak
        with lock:
            active += 1
            peak = max(peak, active)
        barrier.wait()
        with lock:
            active -= 1
            done.append(1)
        return 1

    tasks = {k: Task(work) for k in "abcd"}
    tasks["join"] = Task(lambda: len(done), tuple(tasks))
    assert run(tasks, max_concurrency=2) == dict(a=1, b=1, c=1, d=1, join=4)
    assert peak == 2


def test_failure_modes():
    log = []

    def broken():
        raise LookupError("original")

    tasks = {"a": Task(broken), "b": Task(lambda: log.append("b"), ("a",)),
             "c": Task(int, ("b",)), "z": Task(lambda: log.append("z"))}
    with pytest.raises(LookupError, match="original"):
        run(tasks, fail_fast=True)
    assert not log
    assert run(tasks, fail_fast=False) == {"z": None}
    assert log == ["z"]


def test_cycle_preflight():
    log = []
    tasks = {"a": Task(lambda: log.append(1)), "x": Task(int, ("y",)),
             "y": Task(int, ("z",)), "z": Task(int, ("x",))}
    with pytest.raises(ValueError) as err:
        run(tasks)
    assert not log
    assert any(path in str(err.value) for path in
               ("x -> y -> z -> x", "y -> z -> x -> y", "z -> x -> y -> z",
                "x -> z -> y -> x", "z -> y -> x -> z", "y -> x -> z -> y"))
