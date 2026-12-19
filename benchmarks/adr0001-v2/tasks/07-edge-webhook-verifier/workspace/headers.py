from __future__ import annotations

from dataclasses import dataclass

from crypto import SignatureError

SIGNATURE_HEADER = "x-webhook-signature"
DELIVERY_ID_HEADER = "x-webhook-id"


@dataclass(frozen=True)
class ParsedSignatureHeader:
    timestamp: int
    signatures: tuple[str, ...]


def get_header(headers: dict[str, str], name: str) -> str | None:
    target = name.lower()
    for key, value in headers.items():
        if key.lower() == target:
            return value
    return None


def parse_signature_header(header_value: str | None) -> ParsedSignatureHeader:
    """Parse ``t=<unix_int>,v1=<hex>[,v1=<hex>...]`` signature header."""
    if not header_value or not header_value.strip():
        raise SignatureError("missing signature header")
    timestamp: int | None = None
    signatures: list[str] = []
    for raw_part in header_value.split(","):
        part = raw_part.strip()
        if not part:
            continue
        if "=" not in part:
            raise SignatureError(f"malformed signature component: {part!r}")
        key, value = part.split("=", 1)
        key = key.strip()
        value = value.strip()
        if key == "t":
            try:
                timestamp = int(value)
            except ValueError as exc:
                raise SignatureError(f"invalid timestamp: {value!r}") from exc
        elif key == "v1":
            if not value:
                raise SignatureError("empty v1 signature")
            signatures.append(value.lower())
    if timestamp is None:
        raise SignatureError("signature header missing timestamp")
    if not signatures:
        raise SignatureError("signature header missing v1 signature")
    return ParsedSignatureHeader(timestamp=timestamp, signatures=tuple(signatures))
