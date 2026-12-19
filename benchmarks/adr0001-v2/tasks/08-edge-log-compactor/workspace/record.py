from __future__ import annotations

import struct
from dataclasses import dataclass
from typing import Literal

from crc import CorruptionError, compute_crc32, verify_crc32

OP_PUT = 1
OP_DELETE = 2
HEADER_STRUCT = struct.Struct(">IBII")  # crc32 (4), op (1), key_len (4), val_len (4)
HEADER_SIZE = HEADER_STRUCT.size
BODY_PREFIX_STRUCT = struct.Struct(">BII")  # op (1), key_len (4), val_len (4)

OpKind = Literal["put", "delete"]


@dataclass(frozen=True)
class Record:
    op: OpKind
    key: bytes
    value: bytes = b""


@dataclass(frozen=True)
class RecordMeta:
    """Lightweight metadata used during streaming scans without holding values."""

    offset: int
    size: int
    op: OpKind
    key: bytes


def encode_record(record: Record) -> bytes:
    if not isinstance(record.key, (bytes, bytearray)):
        raise TypeError("record key must be bytes")
    if not isinstance(record.value, (bytes, bytearray)):
        raise TypeError("record value must be bytes")
    op_byte = OP_PUT if record.op == "put" else OP_DELETE
    key_b = bytes(record.key)
    val_b = b"" if record.op == "delete" else bytes(record.value)
    body = BODY_PREFIX_STRUCT.pack(op_byte, len(key_b), len(val_b)) + key_b + val_b
    checksum = compute_crc32(body)
    return struct.pack(">I", checksum) + body


def decode_header(raw_header: bytes) -> tuple[int, int, int, int]:
    if len(raw_header) != HEADER_SIZE:
        raise CorruptionError("truncated record header")
    return HEADER_STRUCT.unpack(raw_header)


def decode_record_from_parts(crc: int, op_byte: int, key_len: int, val_len: int, key_b: bytes, val_b: bytes) -> Record:
    if len(key_b) != key_len or len(val_b) != val_len:
        raise CorruptionError("truncated record payload")
    body = BODY_PREFIX_STRUCT.pack(op_byte, key_len, val_len) + key_b + val_b
    if not verify_crc32(body, crc):
        raise CorruptionError("record CRC32 mismatch")
    if op_byte == OP_PUT:
        return Record(op="put", key=key_b, value=val_b)
    if op_byte == OP_DELETE:
        return Record(op="delete", key=key_b, value=b"")
    raise CorruptionError(f"unknown record opcode: {op_byte}")
