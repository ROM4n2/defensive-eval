from __future__ import annotations

import json
from typing import Any


def parse_json_payload(raw_body: bytes) -> Any:
    """Decode raw webhook JSON bytes into Python objects."""
    if not isinstance(raw_body, (bytes, bytearray)):
        raise TypeError("raw_body must be bytes")
    return json.loads(bytes(raw_body).decode("utf-8"))


def canonicalize_payload(raw_body: bytes) -> bytes:
    """Return normalized JSON bytes for signature verification."""
    parsed = parse_json_payload(raw_body)
    return json.dumps(parsed, sort_keys=True, separators=(",", ":")).encode("utf-8")


def extract_event_metadata(payload: Any) -> dict[str, Any]:
    """Extract standard event envelope metadata when payload is a JSON object."""
    if not isinstance(payload, dict):
        return {"has_envelope": False, "keys": []}
    event_id = payload.get("id")
    event_type = payload.get("type") or payload.get("event")
    return {
        "has_envelope": True,
        "id": event_id if isinstance(event_id, str) else None,
        "type": event_type if isinstance(event_type, str) else None,
        "keys": sorted(str(k) for k in payload.keys()),
    }


def parse_json_object(raw_body: bytes) -> dict[str, Any]:
    """Decode raw webhook JSON bytes and ensure the root value is a JSON object."""
    parsed = parse_json_payload(raw_body)
    if not isinstance(parsed, dict):
        raise ValueError("webhook JSON payload must be an object")
    return parsed
