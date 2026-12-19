from __future__ import annotations

from models import Job


def sort_key(job: Job) -> tuple[int, int]:
    """Higher priority first, then FIFO insertion sequence number."""
    return (-job.priority, job.seq)


def pick_next_runnable(
    jobs: list[Job],
    active_by_tenant: dict[str, int],
    max_inflight_per_tenant: int | None,
) -> Job | None:
    """Select the highest-priority eligible queued job respecting per-tenant caps."""
    ordered = sorted(jobs, key=sort_key)
    for job in ordered:
        if max_inflight_per_tenant is not None:
            if active_by_tenant.get(job.tenant, 0) >= max_inflight_per_tenant:
                continue
        return job
    return None
