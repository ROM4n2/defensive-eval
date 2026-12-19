Production incidents exposed four reliability issues in `ResilientClient` and
its circuit breaker stack:

1. After a circuit breaker recovery timeout elapses, concurrent callers storm
   upstream simultaneously instead of allowing a single recovery probe.
2. When a `HALF_OPEN` probe receives a non-retryable 4xx client error, the
   breaker either gets stuck or penalizes the service as if it were still down.
3. A single logical request that exhausts retries trips a threshold-3 breaker
   immediately, and stale failures older than `window_seconds` continue to
   trigger opens even after the window has expired.
4. `HttpError(404)` is retried unnecessarily, and large upstream `Retry-After`
   headers sleep longer than `RetryPolicy.max_delay`.

Repair the client, policy, metrics window, and breaker without breaking existing
public APIs.

Required invariants:
- `CircuitBreaker` allows at most **one** in-flight probe while in `HALF_OPEN`.
  Additional callers entering while a probe is in flight must increment rejected
  metrics and raise `CircuitOpenError`.
- A non-upstream 4xx client error (`400 <= status_code < 500` except `429`) is
  never retryable (`is_retryable` returns `False`, including `404` and `408`)
  and does not count as an upstream failure. If a `HALF_OPEN` probe raises such
  a 4xx client error, the probe slot is released and the breaker transitions
  back to `CLOSED` with failures cleared (proving upstream responded).
- One logical `ResilientClient.call(...)` counts **at most once** in
  `MetricsWindow` failure counts regardless of how many retry attempts run.
  (In particular, retries within a single call must not trip the breaker early;
  record the logical outcome once when the call finishes.)
- `MetricsWindow.failure_count()` and `snapshot()` must prune failures older
  than `window_seconds` (`timestamp <= now - window_seconds`) before reporting.
- `RetryPolicy.backoff_delay` honors a valid non-negative numeric `Retry-After`
  header clamped to `max_delay` (`min(retry_after, max_delay)`).
