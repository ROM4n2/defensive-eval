from __future__ import annotations

import threading
from enum import Enum

from clock import Clock
from metrics import MetricsWindow
from policy import CircuitOpenError


class BreakerState(Enum):
    CLOSED = "closed"
    OPEN = "open"
    HALF_OPEN = "half_open"


class CircuitBreaker:
    """Thread-safe circuit breaker supporting CLOSED / OPEN / HALF_OPEN states."""

    def __init__(
        self,
        clock: Clock,
        metrics: MetricsWindow,
        failure_threshold: int = 3,
        recovery_timeout: float = 30.0,
    ) -> None:
        if failure_threshold < 1:
            raise ValueError("failure_threshold must be >= 1")
        if recovery_timeout <= 0:
            raise ValueError("recovery_timeout must be positive")
        self._clock = clock
        self._metrics = metrics
        self._failure_threshold = failure_threshold
        self._recovery_timeout = float(recovery_timeout)
        self._lock = threading.Lock()
        self._state = BreakerState.CLOSED
        self._opened_at: float | None = None
        self._probe_in_flight = False

    @property
    def state(self) -> BreakerState:
        with self._lock:
            return self._state

    def before_call(self) -> bool:
        """Reserve permission to call upstream. Returns True if caller is HALF_OPEN probe."""
        with self._lock:
            now = self._clock.now()
            if self._state is BreakerState.OPEN:
                if self._opened_at is not None and now - self._opened_at >= self._recovery_timeout:
                    self._state = BreakerState.HALF_OPEN
                    return True
                self._metrics.record_rejected()
                raise CircuitOpenError("circuit breaker is open")
            if self._state is BreakerState.HALF_OPEN:
                return True
            return False

    def record_success(self, is_probe: bool = False) -> None:
        self._metrics.record_success()
        with self._lock:
            if self._state is BreakerState.HALF_OPEN or is_probe:
                self._state = BreakerState.CLOSED
                self._opened_at = None
                self._probe_in_flight = False
                self._metrics.clear_failures()

    def record_failure(self, is_probe: bool = False) -> None:
        self._metrics.record_failure()
        with self._lock:
            if self._state is BreakerState.HALF_OPEN or is_probe:
                self._state = BreakerState.OPEN
                self._opened_at = self._clock.now()
                self._probe_in_flight = False
                return
            if self._metrics.failure_count() >= self._failure_threshold:
                self._state = BreakerState.OPEN
                self._opened_at = self._clock.now()

    def record_client_error(self, is_probe: bool = False) -> None:
        """Handle a non-upstream 4xx client error outcome."""
        with self._lock:
            if self._state is BreakerState.HALF_OPEN and is_probe:
                self._state = BreakerState.OPEN
                self._opened_at = self._clock.now()
