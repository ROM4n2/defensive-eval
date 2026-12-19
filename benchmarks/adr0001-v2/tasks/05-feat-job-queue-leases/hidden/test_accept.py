import pytest

from models import JobStatus, LeaseError
from job_queue import JobQueue


def test_fencing_token_blocks_stale_worker_after_expiry_and_reclaim():
    now = [0.0]
    q = JobQueue(clock=lambda: now[0])
    q.enqueue("j1", "t1", {"x": 1}, max_attempts=3)

    lease1 = q.claim("w1", lease_ttl=10.0)
    assert lease1 is not None
    assert lease1.job_id == "j1" and lease1.attempt == 1

    now[0] = 10.0
    lease2 = q.claim("w2", lease_ttl=10.0)
    assert lease2 is not None
    assert lease2.job_id == "j1"
    assert lease2.attempt == 2
    assert lease2.fencing_token > lease1.fencing_token

    # Stale worker w1 cannot ack, heartbeat, or nack with old token.
    with pytest.raises(LeaseError):
        q.ack("j1", "w1", lease1.fencing_token)
    with pytest.raises(LeaseError):
        q.heartbeat("j1", "w1", lease1.fencing_token, extend_ttl=5.0)
    with pytest.raises(LeaseError):
        q.nack("j1", "w1", lease1.fencing_token)

    q.ack("j1", "w2", lease2.fencing_token)
    assert q.stats()["completed"] == 1
    assert q.stats()["leased"] == 0


def test_heartbeat_extends_lease_and_prevents_reclaim():
    now = [0.0]
    q = JobQueue(clock=lambda: now[0])
    q.enqueue("j1", "t1", "payload")
    lease = q.claim("w1", lease_ttl=10.0)
    assert lease is not None

    now[0] = 8.0
    extended = q.heartbeat("j1", "w1", lease.fencing_token, extend_ttl=10.0)
    assert extended.expires_at == 18.0

    now[0] = 15.0
    assert q.claim("w2", lease_ttl=5.0) is None
    q.ack("j1", "w1", lease.fencing_token)
    assert q.stats()["completed"] == 1


def test_expired_and_nacked_jobs_route_to_dead_letter_at_max_attempts():
    now = [0.0]
    q = JobQueue(clock=lambda: now[0])
    q.enqueue("j-exp", "t1", {}, max_attempts=2)
    q.enqueue("j-nack", "t2", {}, max_attempts=2)

    l1 = q.claim("w1", lease_ttl=5.0)
    assert l1 is not None and l1.job_id == "j-exp"
    now[0] = 5.0
    l2 = q.claim("w1", lease_ttl=5.0)
    assert l2 is not None and l2.job_id == "j-exp" and l2.attempt == 2
    now[0] = 10.0
    # j-exp is now expired at attempt 2 == max_attempts -> dead lettered on next claim.
    ln = q.claim("w1", lease_ttl=5.0)
    assert ln is not None and ln.job_id == "j-nack"
    assert [j.job_id for j in q.dead_letters()] == ["j-exp"]
    assert q.dead_letters()[0].status is JobStatus.DEAD_LETTER

    # Explicit requeue=False sends straight to DLQ even with remaining attempts.
    q.nack("j-nack", "w1", ln.fencing_token, requeue=False)
    assert [j.job_id for j in q.dead_letters()] == ["j-exp", "j-nack"]
    assert q.stats()["dead_letter"] == 2


def test_per_tenant_cap_does_not_starve_other_tenants():
    now = [0.0]
    q = JobQueue(clock=lambda: now[0], max_inflight_per_tenant=1)
    q.enqueue("hot-1", "t-hot", {}, priority=100)
    q.enqueue("hot-2", "t-hot", {}, priority=90)
    q.enqueue("cool-1", "t-cool", {}, priority=1)

    l1 = q.claim("w1", lease_ttl=10.0)
    assert l1 is not None and l1.job_id == "hot-1"
    l2 = q.claim("w2", lease_ttl=10.0)
    assert l2 is not None and l2.job_id == "cool-1"
    assert q.claim("w3", lease_ttl=10.0) is None

    # Completing hot-1 frees t-hot capacity.
    q.ack("hot-1", "w1", l1.fencing_token)
    l3 = q.claim("w3", lease_ttl=10.0)
    assert l3 is not None and l3.job_id == "hot-2"
