Extend `job_queue.JobQueue` with worker lease management, fencing tokens, automatic
expired-lease reclamation, dead-letter routing, and per-tenant concurrency caps.
Preserve existing `enqueue`, `peek`, `stats`, and `dead_letters` APIs and
priority/FIFO ordering (higher integer `priority` runs first; ties use FIFO).

Add these methods to `JobQueue` (using the injected `clock`, `Lease`, and
`LeaseError` already defined in `models.py`):

- `claim(worker_id: str, lease_ttl: float) -> Lease | None`:
  - Reject empty `worker_id` or `lease_ttl <= 0` with `ValueError`.
  - First reclaim all expired leases (`now >= job.lease_expires_at`): if
    `job.attempts >= job.max_attempts`, move to dead-letter queue; otherwise
    clear `worker_id`/`lease_expires_at` and return the job to `QUEUED`
    (preserving its original FIFO `seq`).
  - Pick the highest-priority eligible queued job (FIFO tie-break) whose tenant
    has fewer than `max_inflight_per_tenant` currently `LEASED` jobs (if the cap
    is set). Skip saturated tenants without starving uncapped tenants.
  - If eligible job found: set status `LEASED`, increment `attempts`, assign a
    strictly increasing integer `fencing_token`, set `worker_id`, set
    `lease_expires_at = now + lease_ttl`, and return a `Lease`. Otherwise return
    `None`.
- `heartbeat(job_id: str, worker_id: str, fencing_token: int, extend_ttl: float) -> Lease`:
  - Reject `extend_ttl <= 0` with `ValueError`.
  - Reclaim expired leases first. Validate the job is currently `LEASED` with
    matching `(worker_id, fencing_token)`; otherwise raise `LeaseError`.
  - Extend `lease_expires_at = now + extend_ttl` and return the updated `Lease`.
- `ack(job_id: str, worker_id: str, fencing_token: int) -> None`:
  - Reclaim expired leases first. Validate active `LEASED` ownership and
    `fencing_token`; otherwise raise `LeaseError`.
  - Mark job `COMPLETED` and clear `worker_id` / `lease_expires_at`.
- `nack(job_id: str, worker_id: str, fencing_token: int, requeue: bool = True) -> None`:
  - Reclaim expired leases first. Validate active `LEASED` ownership and
    `fencing_token`; otherwise raise `LeaseError`.
  - If `requeue` is true and `attempts < max_attempts`, clear lease fields and
    return job to `QUEUED` (preserving its original FIFO `seq`); otherwise move
    it to dead-letter queue.
- `stats()` and `dead_letters()` should also reflect reclaimed expired leases
  using the current clock.
