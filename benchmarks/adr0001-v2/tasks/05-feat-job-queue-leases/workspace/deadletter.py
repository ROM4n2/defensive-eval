from __future__ import annotations

from models import Job, JobStatus


class DeadLetterQueue:
    """Stores jobs that exhausted max_attempts or were explicitly dead-lettered."""

    def __init__(self) -> None:
        self._items: list[Job] = []

    def push(self, job: Job, reason: str = "") -> None:
        job.status = JobStatus.DEAD_LETTER
        job.worker_id = None
        job.lease_expires_at = None
        if reason:
            job.last_error = reason
        self._items.append(job)

    def list_all(self) -> list[Job]:
        return list(self._items)

    def list_for_tenant(self, tenant: str) -> list[Job]:
        return [job for job in self._items if job.tenant == tenant]

    def find(self, job_id: str) -> Job | None:
        for job in self._items:
            if job.job_id == job_id:
                return job
        return None

    def pop_by_id(self, job_id: str) -> Job | None:
        for idx, job in enumerate(self._items):
            if job.job_id == job_id:
                return self._items.pop(idx)
        return None

    def reasons(self) -> dict[str, str | None]:
        return {job.job_id: job.last_error for job in self._items}

    def __len__(self) -> int:
        return len(self._items)
