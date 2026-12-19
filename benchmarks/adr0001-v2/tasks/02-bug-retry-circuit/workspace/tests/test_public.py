from breaker import BreakerState, CircuitBreaker
from client import ResilientClient
from clock import FakeClock
from metrics import MetricsWindow
from policy import CircuitOpenError, HttpError, RetryPolicy
import pytest


def test_call_succeeds_after_transient_503():
    clock = FakeClock()
    client = ResilientClient(clock=clock, policy=RetryPolicy(max_attempts=3, base_delay=0.5, max_delay=2.0))
    calls = [0]

    def flaky():
        calls[0] += 1
        if calls[0] < 3:
            raise HttpError(503, "unavailable")
        return "ok"

    assert client.call(flaky) == "ok"
    assert calls[0] == 3
    assert clock.sleeps == [0.5, 1.0]
    assert client.breaker.state is BreakerState.CLOSED


def test_breaker_opens_after_threshold_upstream_failures():
    clock = FakeClock()
    metrics = MetricsWindow(clock, window_seconds=60.0)
    breaker = CircuitBreaker(clock, metrics, failure_threshold=3, recovery_timeout=10.0)
    client = ResilientClient(clock=clock, policy=RetryPolicy(max_attempts=1), breaker=breaker, metrics=metrics)

    for _ in range(3):
        with pytest.raises(HttpError):
            client.call(lambda: (_ for _ in ()).throw(HttpError(500)))

    assert breaker.state is BreakerState.OPEN
    with pytest.raises(CircuitOpenError):
        client.call(lambda: "blocked")


def test_half_open_probe_success_closes_breaker():
    clock = FakeClock()
    metrics = MetricsWindow(clock, window_seconds=60.0)
    breaker = CircuitBreaker(clock, metrics, failure_threshold=1, recovery_timeout=10.0)
    client = ResilientClient(clock=clock, policy=RetryPolicy(max_attempts=1), breaker=breaker, metrics=metrics)

    with pytest.raises(HttpError):
        client.call(lambda: (_ for _ in ()).throw(HttpError(502)))
    assert breaker.state is BreakerState.OPEN

    clock.advance(10.0)
    assert client.call(lambda: "recovered") == "recovered"
    assert breaker.state is BreakerState.CLOSED


def test_non_retryable_400_does_not_open_breaker():
    clock = FakeClock()
    metrics = MetricsWindow(clock, window_seconds=60.0)
    breaker = CircuitBreaker(clock, metrics, failure_threshold=1, recovery_timeout=10.0)
    client = ResilientClient(clock=clock, policy=RetryPolicy(max_attempts=3), breaker=breaker, metrics=metrics)

    calls = [0]

    def bad_request():
        calls[0] += 1
        raise HttpError(400, "bad input")

    with pytest.raises(HttpError):
        client.call(bad_request)
    assert calls[0] == 1
    assert breaker.state is BreakerState.CLOSED
