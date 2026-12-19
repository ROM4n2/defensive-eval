from __future__ import annotations

import threading
from collections import deque

from clock import Clock


class MetricsWindow:
    """Thread-safe sliding-window counter for logical upstream outcomes."""

    def __init__(self, clock: Clock, window_seconds: float = 60.0) -> None:
        if window_seconds <= 0:
            raise ValueError("window_seconds must be positive")
        self._clock = clock
        self._window_seconds = float(window_seconds)
        self._lock = threading.Lock()
        self._failures: deque[float] = deque()
        self._successes: deque[float] = deque()
        self._total_attempts = 0
        self._rejected = 0

    def _prune(self, bucket: deque[float], now: float) -> None:
        cutoff = now - self._window_seconds
        while bucket and bucket[0] <= cutoff:
            bucket.popleft()

    def record_attempt(self) -> None:
        with self._lock:
            self._total_attempts += 1

    def record_rejected(self) -> None:
        with self._lock:
            self._rejected += 1

    def record_failure(self) -> None:
        with self._lock:
            now = self._clock.now()
            self._prune(self._failures, now)
            self._failures.append(now)

    def record_success(self) -> None:
        with self._lock:
            now = self._clock.now()
            self._prune(self._successes, now)
            self._successes.append(now)

    def failure_count(self) -> int:
        with self._lock:
            return len(self._failures)

    def success_count(self) -> int:
        with self._lock:
            return len(self._successes)

    def clear_failures(self) -> None:
        with self._lock:
            self._failures.clear()

    def snapshot(self) -> dict[str, int]:
        with self._lock:
            now = self._clock.now()
            self._prune(self._successes, now)
            return {
                "failures": len(self._failures),
                "successes": len(self._successes),
                "attempts": self._total_attempts,
                "rejected": self._rejected,
            }
