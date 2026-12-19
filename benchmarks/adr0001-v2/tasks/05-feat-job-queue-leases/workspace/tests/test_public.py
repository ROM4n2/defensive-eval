from models import JobStatus
from job_queue import JobQueue
import pytest


def test_enqueue_and_priority_fifo_order():
    q = JobQueue()
    q.enqueue("j-low", "t1", {"v": 1}, priority=1)
    q.enqueue("j-high-1", "t1", {"v": 2}, priority=10)
    q.enqueue("j-high-2", "t2", {"v": 3}, priority=10)
    top = q.peek()
    assert top is not None and top.job_id == "j-high-1"


def test_duplicate_job_id_rejected():
    q = JobQueue()
    q.enqueue("dup", "t1", {})
    with pytest.raises(ValueError):
        q.enqueue("dup", "t1", {})


def test_stats_counts_queued_jobs():
    q = JobQueue()
    q.enqueue("a", "t1", {})
    q.enqueue("b", "t2", {})
    assert q.stats() == {"queued": 2, "leased": 0, "completed": 0, "dead_letter": 0}


def test_empty_queue_peek_and_dead_letters():
    q = JobQueue()
    assert q.peek() is None
    assert q.dead_letters() == []
