from __future__ import annotations

import zlib


class CorruptionError(RuntimeError):
    """Raised when a sealed segment or non-trailing record fails integrity verification."""


def compute_crc32(data: bytes) -> int:
    """Return unsigned 32-bit CRC32 checksum."""
    return zlib.crc32(data) & 0xFFFFFFFF


def verify_crc32(data: bytes, expected_crc: int) -> bool:
    return compute_crc32(data) == (expected_crc & 0xFFFFFFFF)
