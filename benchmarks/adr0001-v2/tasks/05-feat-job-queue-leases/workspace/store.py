from __future__ import annotations

from models import Job, JobStatus


class JobStore:
    """In-memory backing store for jobs indexed by job_id."""

    def __init__(self) -> None:
        self._jobs: dict[str, Job] = {}
        self._seq = 0
        self._fence = 0

    def next_seq(self) -> int:
        self._seq += 1
        return self._seq

    def next_fencing_token(self) -> int:
        self._fence += 1
        return self._fence

    def add(self, job: Job) -> None:
        if job.job_id in self._jobs:
            raise ValueError(f"job already exists: {job.job_id}")
        self._jobs[job.job_id] = job

    def get(self, job_id: str) -> Job:
        if job_id not in self._jobs:
            raise KeyError(f"unknown job: {job_id}")
        return self._jobs[job_id]

    def queued(self) -> list[Job]:
        return [j for j in self._jobs.values() if j.status is JobStatus.QUEUED]

    def leased(self) -> list[Job]:
        return [j for j in self._jobs.values() if j.status is JobStatus.LEASED]

    def all_jobs(self) -> list[Job]:
        return list(self._jobs.values())

    def jobs_for_tenant(self, tenant: str) -> list[Job]:
        return [j for j in self._jobs.values() if j.tenant == tenant]

    def completed_ids(self) -> list[str]:
        return sorted(j.job_id for j in self._jobs.values() if j.status is JobStatus.COMPLETED)

    def remove(self, job_id: str) -> bool:
        return self._jobs.pop(job_id, None) is not None

    def active_counts_by_tenant(self) -> dict[str, int]:
        counts: dict[str, int] = {}
        for job in self._jobs.values():
            if job.status is JobStatus.LEASED:
                counts[job.tenant] = counts.get(job.tenant, 0) + 1
        return counts
