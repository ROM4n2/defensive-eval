from __future__ import annotations

from dataclasses import dataclass


class HttpError(Exception):
    """Base HTTP response error raised by transport functions."""

    def __init__(
        self,
        status_code: int,
        message: str = "",
        headers: dict[str, str] | None = None,
    ) -> None:
        super().__init__(message or f"HTTP {status_code}")
        self.status_code = status_code
        self.headers = {k.lower(): v for k, v in (headers or {}).items()}


class CircuitOpenError(RuntimeError):
    """Raised when a request is rejected by an OPEN or busy HALF_OPEN breaker."""


@dataclass(frozen=True)
class RetryPolicy:
    """Retry classification and backoff timing parameters."""

    max_attempts: int = 3
    base_delay: float = 0.1
    max_delay: float = 5.0
    retryable_statuses: frozenset[int] = frozenset({429, 500, 502, 503, 504})

    def __post_init__(self) -> None:
        if self.max_attempts < 1:
            raise ValueError("max_attempts must be >= 1")
        if self.base_delay < 0 or self.max_delay < 0:
            raise ValueError("delays must be non-negative")

    def is_retryable(self, exc: BaseException) -> bool:
        if isinstance(exc, HttpError):
            if 400 <= exc.status_code < 500 and exc.status_code != 429:
                return exc.status_code in (404, 408)
            return exc.status_code in self.retryable_statuses
        return isinstance(exc, (TimeoutError, ConnectionError, OSError))

    def is_upstream_failure(self, exc: BaseException) -> bool:
        if isinstance(exc, HttpError):
            return exc.status_code == 429 or exc.status_code >= 500
        return isinstance(exc, (TimeoutError, ConnectionError, OSError))

    def parse_retry_after(self, exc: BaseException) -> float | None:
        if not isinstance(exc, HttpError):
            return None
        raw = exc.headers.get("retry-after")
        if raw is None:
            return None
        try:
            value = float(raw.strip())
        except ValueError:
            return None
        return value if value >= 0 else None

    def backoff_delay(self, attempt_index: int, exc: BaseException) -> float:
        retry_after = self.parse_retry_after(exc)
        if retry_after is not None:
            return retry_after
        computed = self.base_delay * (2 ** max(0, attempt_index))
        return min(computed, self.max_delay)
