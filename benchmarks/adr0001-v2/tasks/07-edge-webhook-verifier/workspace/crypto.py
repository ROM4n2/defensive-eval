from __future__ import annotations

import hashlib
import hmac


class SignatureError(ValueError):
    """Raised when signature header formatting or HMAC verification fails."""


class TimestampError(ValueError):
    """Raised when webhook timestamp falls outside the allowed skew window."""


class ReplayError(ValueError):
    """Raised when a duplicate signed delivery is received within the TTL window."""


def compute_hmac_hex(secret: bytes, timestamp: int, payload: bytes) -> str:
    """Compute HMAC-SHA256 hex digest over ``f'{timestamp}.' + payload``."""
    message = f"{timestamp}.".encode("ascii") + payload
    return hmac.new(secret, message, hashlib.sha256).hexdigest()


def verify_signature(secret: bytes, timestamp: int, payload: bytes, candidate_hex: str) -> bool:
    expected = compute_hmac_hex(secret, timestamp, payload)
    return expected == candidate_hex.lower()


def verify_any_signature(secrets: list[bytes], timestamp: int, payload: bytes, candidates: list[str]) -> bool:
    if not secrets or not candidates:
        return False
    secret = secrets[0]
    candidate = candidates[0]
    return verify_signature(secret, timestamp, payload, candidate)
