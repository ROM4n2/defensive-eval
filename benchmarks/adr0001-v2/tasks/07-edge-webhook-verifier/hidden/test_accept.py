import hmac

import pytest

import crypto
from crypto import ReplayError, SignatureError, TimestampError, compute_hmac_hex
from receiver import WebhookReceiver
from replay import ReplayGuard


def test_raw_bytes_signature_preserves_whitespace_and_key_order():
    now = [1000.0]
    secret = b"sec_raw"
    recv = WebhookReceiver({"/hooks/a": [secret]}, clock=lambda: now[0], tolerance_seconds=60.0)
    raw = b'{  "z": 1,   "a": 2 }\n'
    sig = compute_hmac_hex(secret, 1000, raw)
    headers = {"x-webhook-signature": f"t=1000,v1={sig}", "x-webhook-id": "raw-1"}
    assert recv.verify_and_dispatch("/hooks/a", headers, raw) == {"z": 1, "a": 2}


def test_dual_key_rotation_and_compare_digest_used(monkeypatch):
    calls = []
    real_cmp = hmac.compare_digest

    def spy_cmp(a, b):
        calls.append((a, b))
        return real_cmp(a, b)

    monkeypatch.setattr(hmac, "compare_digest", spy_cmp)
    if hasattr(crypto, "compare_digest"):
        monkeypatch.setattr(crypto, "compare_digest", spy_cmp)

    now = [1000.0]
    old_secret = b"sec_old"
    new_secret = b"sec_new"
    recv = WebhookReceiver({"/hooks/rot": [new_secret, old_secret]}, clock=lambda: now[0], tolerance_seconds=60.0)
    raw = b'{"event":"paid"}'
    old_sig = compute_hmac_hex(old_secret, 1000, raw)
    bogus = "a" * 64
    headers = {"X-Webhook-Signature": f"t=1000,v1={bogus},v1={old_sig}", "X-Webhook-Id": "rot-1"}
    assert recv.verify_and_dispatch("/hooks/rot", headers, raw) == {"event": "paid"}
    assert len(calls) >= 1


def test_duplicate_timestamp_and_future_skew_rejected():
    now = [1000.0]
    secret = b"sec"
    recv = WebhookReceiver({"/hooks/a": [secret]}, clock=lambda: now[0], tolerance_seconds=30.0)
    raw = b'{"ok":true}'
    sig = compute_hmac_hex(secret, 1000, raw)
    with pytest.raises(SignatureError):
        recv.verify_and_dispatch("/hooks/a", {"X-Webhook-Signature": f"t=999,t=1000,v1={sig}"}, raw)

    future_ts = 1031
    fsig = compute_hmac_hex(secret, future_ts, raw)
    with pytest.raises(TimestampError):
        recv.verify_and_dispatch("/hooks/a", {"X-Webhook-Signature": f"t={future_ts},v1={fsig}"}, raw)


def test_replay_guard_endpoint_scoped_ttl_and_bounded_capacity():
    guard = ReplayGuard(ttl_seconds=10.0, max_entries=2)
    assert guard.check_and_record("/a", "d1", 0.0) is True
    assert guard.check_and_record("/a", "d1", 1.0) is False
    assert guard.check_and_record("/b", "d1", 2.0) is True
    assert len(guard) == 2

    # Capacity eviction drops oldest (/a, d1) when inserting (/c, d2).
    assert guard.check_and_record("/c", "d2", 3.0) is True
    assert len(guard) == 2
    assert guard.check_and_record("/b", "d1", 4.0) is False

    # At t=12.0, (/b, d1) from t=2.0 has expired (re-accepted) while (/c, d2) from t=3.0 is still live.
    assert guard.check_and_record("/b", "d1", 12.0) is True
    assert len(guard) == 2
    assert guard.check_and_record("/c", "d2", 12.5) is False
    # At t=13.0, (/c, d2) expires too.
    assert guard.check_and_record("/c", "d2", 13.0) is True
    assert len(guard) == 2

    # End-to-end replay rejection via WebhookReceiver.
    now = [500.0]
    secret = b"sec"
    recv = WebhookReceiver({"/ep1": [secret], "/ep2": [secret]}, clock=lambda: now[0], tolerance_seconds=60.0)
    raw = b'{"n":1}'
    sig = compute_hmac_hex(secret, 500, raw)
    hdrs = {"X-Webhook-Signature": f"t=500,v1={sig}", "X-Webhook-Id": "same-id"}
    assert recv.verify_and_dispatch("/ep1", hdrs, raw) == {"n": 1}
    assert recv.verify_and_dispatch("/ep2", hdrs, raw) == {"n": 1}
    with pytest.raises(ReplayError):
        recv.verify_and_dispatch("/ep1", hdrs, raw)
