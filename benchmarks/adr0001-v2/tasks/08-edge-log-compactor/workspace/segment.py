from __future__ import annotations

from collections.abc import Iterator
from pathlib import Path

from crc import CorruptionError
from record import HEADER_SIZE, OP_DELETE, OP_PUT, Record, RecordMeta, decode_header, decode_record_from_parts, encode_record


def segment_path(directory: Path, segment_id: int) -> Path:
    return directory / f"{segment_id:06d}.seg"


def list_segment_ids(directory: Path) -> list[int]:
    ids: list[int] = []
    if not directory.exists():
        return ids
    for path in directory.iterdir():
        if path.is_file() and path.suffix == ".seg" and path.stem.isdigit():
            ids.append(int(path.stem))
    return sorted(ids)


class SegmentFile:
    """Append-only binary WAL segment file with CRC-framed records."""

    def __init__(self, path: Path, segment_id: int) -> None:
        self.path = path
        self.segment_id = segment_id

    def append(self, record: Record) -> int:
        encoded = encode_record(record)
        self.path.parent.mkdir(parents=True, exist_ok=True)
        with self.path.open("ab") as fh:
            offset = fh.tell()
            fh.write(encoded)
            fh.flush()
        return offset

    def read_at(self, offset: int) -> Record:
        with self.path.open("rb") as fh:
            fh.seek(offset)
            header = fh.read(HEADER_SIZE)
            crc, op_byte, key_len, val_len = decode_header(header)
            key_b = fh.read(key_len)
            val_b = fh.read(val_len)
            return decode_record_from_parts(crc, op_byte, key_len, val_len, key_b, val_b)

    def iter_meta(self, *, allow_torn_tail: bool = False) -> Iterator[RecordMeta]:
        if not self.path.exists():
            return
        file_size = self.path.stat().st_size
        with self.path.open("rb") as fh:
            offset = 0
            while offset < file_size:
                fh.seek(offset)
                raw_hdr = fh.read(HEADER_SIZE)
                if len(raw_hdr) < HEADER_SIZE:
                    if allow_torn_tail:
                        return
                    raise CorruptionError(f"truncated header at offset {offset} in {self.path.name}")
                crc, op_byte, key_len, val_len = decode_header(raw_hdr)
                rec_size = HEADER_SIZE + key_len + val_len
                if offset + rec_size > file_size:
                    if allow_torn_tail:
                        return
                    raise CorruptionError(f"truncated payload at offset {offset} in {self.path.name}")
                key_b = fh.read(key_len)
                val_b = fh.read(val_len)
                try:
                    rec = decode_record_from_parts(crc, op_byte, key_len, val_len, key_b, val_b)
                except CorruptionError:
                    if allow_torn_tail:
                        return
                    raise
                yield RecordMeta(offset=offset, size=rec_size, op=rec.op, key=rec.key)
                offset += rec_size
                _ = OP_PUT, OP_DELETE

    def size_bytes(self) -> int:
        return self.path.stat().st_size if self.path.exists() else 0

    def delete(self) -> None:
        if self.path.exists():
            self.path.unlink()
