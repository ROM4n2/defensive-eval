from concurrent.futures import ThreadPoolExecutor
from threading import Barrier, Lock

import pytest

from breaker import BreakerState, CircuitBreaker
from client import ResilientClient
from clock import FakeClock
from metrics import MetricsWindow
from policy import CircuitOpenError, HttpError, RetryPolicy


def test_half_open_allows_only_single_concurrent_probe():
    clock = FakeClock()
    metrics = MetricsWindow(clock, window_seconds=60.0)
    breaker = CircuitBreaker(clock, metrics, failure_threshold=1, recovery_timeout=10.0)
    client = ResilientClient(clock=clock, policy=RetryPolicy(max_attempts=1), breaker=breaker, metrics=metrics)

    with pytest.raises(HttpError):
        client.call(lambda: (_ for _ in ()).throw(HttpError(503)))
    assert breaker.state is BreakerState.OPEN

    clock.advance(10.0)
    entered = Barrier(2, timeout=3)
    release = Barrier(2, timeout=3)
    lock = Lock()
    outcomes: list[str] = []

    def worker(idx: int):
        def probe():
            entered.wait()
            release.wait()
            return f"ok-{idx}"

        try:
            if idx == 0:
                res = client.call(probe)
            else:
                # Wait until worker 0 is inside probe before attempting call.
                entered.wait()
                try:
                    res = client.call(lambda: "second-should-be-blocked")
                finally:
                    release.wait()
            with lock:
                outcomes.append(res)
        except CircuitOpenError:
            with lock:
                outcomes.append("rejected")

    with ThreadPoolExecutor(max_workers=2) as pool:
        list(pool.map(worker, [0, 1]))

    assert sorted(outcomes) == ["ok-0", "rejected"]
    assert breaker.state is BreakerState.CLOSED
    assert metrics.snapshot()["rejected"] >= 1


def test_half_open_probe_4xx_releases_slot_and_closes_breaker():
    clock = FakeClock()
    metrics = MetricsWindow(clock, window_seconds=60.0)
    breaker = CircuitBreaker(clock, metrics, failure_threshold=1, recovery_timeout=10.0)
    client = ResilientClient(clock=clock, policy=RetryPolicy(max_attempts=3), breaker=breaker, metrics=metrics)

    with pytest.raises(HttpError):
        client.call(lambda: (_ for _ in ()).throw(HttpError(500)))
    assert breaker.state is BreakerState.OPEN

    clock.advance(10.0)
    with pytest.raises(HttpError) as exc:
        client.call(lambda: (_ for _ in ()).throw(HttpError(404, "not found")))
    assert exc.value.status_code == 404
    assert breaker.state is BreakerState.CLOSED
    assert metrics.failure_count() == 0
    assert client.call(lambda: "subsequent-ok") == "subsequent-ok"


def test_single_logical_call_with_retries_counts_once():
    clock = FakeClock()
    metrics = MetricsWindow(clock, window_seconds=60.0)
    breaker = CircuitBreaker(clock, metrics, failure_threshold=3, recovery_timeout=30.0)
    policy = RetryPolicy(max_attempts=4, base_delay=0.1, max_delay=1.0)
    client = ResilientClient(clock=clock, policy=policy, breaker=breaker, metrics=metrics)

    calls = [0]

    def always_503():
        calls[0] += 1
        raise HttpError(503)

    with pytest.raises(HttpError):
        client.call(always_503)
    assert calls[0] == 4
    assert metrics.failure_count() == 1
    assert breaker.state is BreakerState.CLOSED

    # Second logical failing call still keeps breaker closed (2 < 3).
    with pytest.raises(HttpError):
        client.call(always_503)
    assert metrics.failure_count() == 2
    assert breaker.state is BreakerState.CLOSED

    # Third logical failing call opens the breaker.
    with pytest.raises(HttpError):
        client.call(always_503)
    assert breaker.state is BreakerState.OPEN


def test_sliding_window_expires_stale_failures():
    clock = FakeClock()
    metrics = MetricsWindow(clock, window_seconds=10.0)
    breaker = CircuitBreaker(clock, metrics, failure_threshold=2, recovery_timeout=30.0)
    client = ResilientClient(clock=clock, policy=RetryPolicy(max_attempts=1), breaker=breaker, metrics=metrics)

    with pytest.raises(HttpError):
        client.call(lambda: (_ for _ in ()).throw(HttpError(500)))
    assert metrics.failure_count() == 1

    clock.advance(11.0)
    assert metrics.failure_count() == 0
    assert metrics.snapshot()["failures"] == 0

    with pytest.raises(HttpError):
        client.call(lambda: (_ for _ in ()).throw(HttpError(500)))
    assert metrics.failure_count() == 1
    assert breaker.state is BreakerState.CLOSED


def test_retry_after_capped_and_404_408_not_retried():
    clock = FakeClock()
    policy = RetryPolicy(max_attempts=3, base_delay=0.2, max_delay=1.5)
    client = ResilientClient(clock=clock, policy=policy)

    attempts = [0]

    def rate_limited():
        attempts[0] += 1
        if attempts[0] == 1:
            raise HttpError(429, "slow down", headers={"Retry-After": "120"})
        return "done"

    assert client.call(rate_limited) == "done"
    assert clock.sleeps == [1.5]

    for status in (404, 408):
        seen = [0]

        def fail(code=status):
            seen[0] += 1
            raise HttpError(code)

        with pytest.raises(HttpError):
            client.call(fail)
        assert seen[0] == 1
