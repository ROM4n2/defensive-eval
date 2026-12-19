from __future__ import annotations

from dataclasses import dataclass
from enum import Enum
from typing import Any


class LeaseError(RuntimeError):
    """Raised when a worker attempts to heartbeat, ack, or nack an invalid/stale lease."""


class JobStatus(Enum):
    QUEUED = "queued"
    LEASED = "leased"
    COMPLETED = "completed"
    DEAD_LETTER = "dead_letter"


@dataclass
class Job:
    """Represents a queued work item. Higher integer priority runs first; ties use FIFO seq."""

    job_id: str
    tenant: str
    payload: Any
    priority: int = 0
    seq: int = 0
    max_attempts: int = 3
    attempts: int = 0
    status: JobStatus = JobStatus.QUEUED
    worker_id: str | None = None
    fencing_token: int | None = None
    lease_expires_at: float | None = None
    last_error: str | None = None


@dataclass(frozen=True)
class Lease:
    """Active worker lease issued by JobQueue.claim()."""

    job_id: str
    tenant: str
    payload: Any
    worker_id: str
    fencing_token: int
    attempt: int
    expires_at: float
