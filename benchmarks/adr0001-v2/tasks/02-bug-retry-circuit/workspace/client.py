from __future__ import annotations

from collections.abc import Callable
from typing import TypeVar

from breaker import CircuitBreaker
from clock import Clock, SystemClock
from metrics import MetricsWindow
from policy import RetryPolicy

T = TypeVar("T")


class ResilientClient:
    """Executes transport calls with retry backoff and circuit-breaker protection."""

    def __init__(
        self,
        clock: Clock | None = None,
        policy: RetryPolicy | None = None,
        breaker: CircuitBreaker | None = None,
        metrics: MetricsWindow | None = None,
    ) -> None:
        self.clock = clock if clock is not None else SystemClock()
        self.policy = policy if policy is not None else RetryPolicy()
        self.metrics = metrics if metrics is not None else MetricsWindow(self.clock)
        self.breaker = breaker if breaker is not None else CircuitBreaker(self.clock, self.metrics)

    def call(self, fn: Callable[[], T]) -> T:
        is_probe = self.breaker.before_call()
        last_exc: BaseException | None = None
        for attempt in range(self.policy.max_attempts):
            self.metrics.record_attempt()
            try:
                result = fn()
            except BaseException as exc:
                last_exc = exc
                if not self.policy.is_upstream_failure(exc):
                    self.breaker.record_client_error(is_probe=is_probe)
                    raise
                self.breaker.record_failure(is_probe=is_probe)
                if not self.policy.is_retryable(exc) or attempt + 1 >= self.policy.max_attempts:
                    raise
                delay = self.policy.backoff_delay(attempt, exc)
                self.clock.sleep(delay)
                continue
            self.breaker.record_success(is_probe=is_probe)
            return result
        assert last_exc is not None
        raise last_exc
