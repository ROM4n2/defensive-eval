from __future__ import annotations

from collections.abc import Callable
from typing import Any

from deadletter import DeadLetterQueue
from models import Job, JobStatus, Lease, LeaseError
from priority import pick_next_runnable, sort_key
from store import JobStore


class JobQueue:
    """Multi-tenant priority job queue."""

    def __init__(
        self,
        clock: Callable[[], float] | None = None,
        max_inflight_per_tenant: int | None = None,
    ) -> None:
        if max_inflight_per_tenant is not None and max_inflight_per_tenant < 1:
            raise ValueError("max_inflight_per_tenant must be >= 1")
        self._clock = clock if clock is not None else (lambda: 0.0)
        self._max_inflight_per_tenant = max_inflight_per_tenant
        self._store = JobStore()
        self._dlq = DeadLetterQueue()

    def enqueue(
        self,
        job_id: str,
        tenant: str,
        payload: Any,
        priority: int = 0,
        max_attempts: int = 3,
    ) -> Job:
        if not job_id or not tenant:
            raise ValueError("job_id and tenant must not be empty")
        if max_attempts < 1:
            raise ValueError("max_attempts must be >= 1")
        job = Job(
            job_id=job_id,
            tenant=tenant,
            payload=payload,
            priority=priority,
            seq=self._store.next_seq(),
            max_attempts=max_attempts,
        )
        self._store.add(job)
        return job

    def peek(self) -> Job | None:
        queued = self._store.queued()
        if not queued:
            return None
        return min(queued, key=sort_key)

    def dead_letters(self) -> list[Job]:
        return self._dlq.list_all()

    def get_job(self, job_id: str) -> Job:
        return self._store.get(job_id)

    def tenant_inflight(self, tenant: str) -> int:
        return self._store.active_counts_by_tenant().get(tenant, 0)

    def purge_completed(self) -> int:
        ids = self._store.completed_ids()
        for job_id in ids:
            self._store.remove(job_id)
        return len(ids)

    def stats(self) -> dict[str, int]:
        counts = {
            "queued": 0,
            "leased": 0,
            "completed": 0,
            "dead_letter": 0,
        }
        for job in self._store.all_jobs():
            counts[job.status.value] += 1
        return counts
