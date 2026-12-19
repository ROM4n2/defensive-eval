from __future__ import annotations

from models import HoldAllocation, Reservation


class ReservationStore:
    """In-memory store of TTL-bounded stock reservations."""

    def __init__(self) -> None:
        self._records: dict[str, Reservation] = {}
        self._counter = 0

    def create(
        self,
        order_id: str,
        allocations: list[HoldAllocation],
        created_at: float,
        ttl_seconds: float,
    ) -> Reservation:
        if ttl_seconds <= 0:
            raise ValueError("ttl_seconds must be positive")
        self._counter += 1
        res_id = f"res-{self._counter:06d}"
        record = Reservation(
            reservation_id=res_id,
            order_id=order_id,
            allocations=list(allocations),
            created_at=created_at,
            expires_at=created_at + ttl_seconds,
        )
        self._records[res_id] = record
        return record

    def get(self, reservation_id: str) -> Reservation:
        return self._records[reservation_id]

    def active_reservations(self) -> list[Reservation]:
        return [r for r in self._records.values() if not r.released and not r.consumed]

    def collect_expired(self, now: float) -> list[Reservation]:
        expired: list[Reservation] = []
        for record in self._records.values():
            if not record.released and not record.consumed and now >= record.expires_at:
                record.released = True
                expired.append(record)
        return expired
