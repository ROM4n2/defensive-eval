import json

import pytest

from crypto import SignatureError, TimestampError, compute_hmac_hex
from receiver import WebhookReceiver


def _make_receiver():
    now = [1000.0]
    secret = b"whsec_primary"
    recv = WebhookReceiver({"/hooks/pay": [secret]}, clock=lambda: now[0], tolerance_seconds=60.0)
    return recv, secret, now


def test_valid_canonical_webhook_dispatches():
    recv, secret, now = _make_receiver()
    body = json.dumps({"amount": 100, "id": "ev_1"}, sort_keys=True, separators=(",", ":")).encode()
    sig = compute_hmac_hex(secret, int(now[0]), body)
    headers = {"X-Webhook-Signature": f"t={int(now[0])},v1={sig}", "X-Webhook-Id": "d1"}
    assert recv.verify_and_dispatch("/hooks/pay", headers, body) == {"amount": 100, "id": "ev_1"}


def test_wrong_signature_rejected():
    recv, _, now = _make_receiver()
    body = b'{"a":1}'
    headers = {"X-Webhook-Signature": f"t={int(now[0])},v1={'0' * 64}"}
    with pytest.raises(SignatureError):
        recv.verify_and_dispatch("/hooks/pay", headers, body)


def test_stale_timestamp_rejected():
    recv, secret, now = _make_receiver()
    body = b'{"a":1}'
    old_ts = int(now[0] - 120)
    sig = compute_hmac_hex(secret, old_ts, body)
    headers = {"X-Webhook-Signature": f"t={old_ts},v1={sig}"}
    with pytest.raises(TimestampError):
        recv.verify_and_dispatch("/hooks/pay", headers, body)


def test_missing_signature_header_rejected():
    recv, _, _ = _make_receiver()
    with pytest.raises(SignatureError):
        recv.verify_and_dispatch("/hooks/pay", {}, b'{"a":1}')
