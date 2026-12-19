from __future__ import annotations

from collections.abc import Callable
from typing import Any

from canonical import canonicalize_payload, parse_json_payload
from crypto import ReplayError, SignatureError, TimestampError, verify_any_signature
from headers import DELIVERY_ID_HEADER, SIGNATURE_HEADER, get_header, parse_signature_header
from replay import ReplayGuard


class WebhookReceiver:
    """Verifies signed webhook deliveries and dispatches parsed payloads."""

    def __init__(
        self,
        secrets_by_endpoint: dict[str, list[bytes]],
        clock: Callable[[], float],
        tolerance_seconds: float = 300.0,
        replay_guard: ReplayGuard | None = None,
    ) -> None:
        if tolerance_seconds < 0:
            raise ValueError("tolerance_seconds must be non-negative")
        self._secrets: dict[str, list[bytes]] = {
            ep: list(keys) for ep, keys in secrets_by_endpoint.items()
        }
        self._clock = clock
        self._tolerance = float(tolerance_seconds)
        self._replay = replay_guard if replay_guard is not None else ReplayGuard(ttl_seconds=max(1.0, tolerance_seconds))

    def rotate_secrets(self, endpoint: str, active_secrets: list[bytes]) -> None:
        self._secrets[endpoint] = list(active_secrets)

    def add_endpoint(self, endpoint: str, secrets: list[bytes]) -> None:
        if not endpoint:
            raise ValueError("endpoint must not be empty")
        if not secrets:
            raise ValueError("at least one secret is required")
        self._secrets[endpoint] = list(secrets)

    def remove_endpoint(self, endpoint: str) -> bool:
        return self._secrets.pop(endpoint, None) is not None

    def registered_endpoints(self) -> list[str]:
        return sorted(self._secrets)

    def active_secret_count(self, endpoint: str) -> int:
        return len(self._secrets.get(endpoint, ()))

    def sign_payload(self, endpoint: str, raw_body: bytes, timestamp: int | None = None) -> dict[str, str]:
        from crypto import compute_hmac_hex

        secrets = self._secrets.get(endpoint)
        if not secrets:
            raise SignatureError(f"unknown endpoint: {endpoint}")
        ts = int(self._clock()) if timestamp is None else int(timestamp)
        parts = [f"t={ts}"]
        for secret in secrets:
            parts.append(f"v1={compute_hmac_hex(secret, ts, raw_body)}")
        return {"X-Webhook-Signature": ",".join(parts)}

    def _validate_timestamp(self, timestamp: int, now: float) -> None:
        if now - timestamp > self._tolerance:
            raise TimestampError(f"webhook timestamp too old: {timestamp}")

    def verify_and_dispatch(
        self,
        endpoint: str,
        headers: dict[str, str],
        raw_body: bytes,
    ) -> Any:
        secrets = self._secrets.get(endpoint)
        if not secrets:
            raise SignatureError(f"unknown endpoint: {endpoint}")

        sig_header = get_header(headers, SIGNATURE_HEADER)
        parsed_sig = parse_signature_header(sig_header)

        now = self._clock()
        self._validate_timestamp(parsed_sig.timestamp, now)

        signed_bytes = canonicalize_payload(raw_body)
        if not verify_any_signature(secrets, parsed_sig.timestamp, signed_bytes, list(parsed_sig.signatures)):
            raise SignatureError("invalid webhook signature")

        delivery_id = get_header(headers, DELIVERY_ID_HEADER) or parsed_sig.signatures[0]
        if not self._replay.check_and_record(endpoint, delivery_id, now):
            raise ReplayError(f"duplicate webhook delivery: {delivery_id}")

        return parse_json_payload(raw_body)
