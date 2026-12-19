from __future__ import annotations

from models import HoldAllocation, OrderItem, OrderRecord, OrderStatus


class OrderStore:
    """Tracks order lifecycle records and lookup by order_id."""

    def __init__(self) -> None:
        self._orders: dict[str, OrderRecord] = {}

    def exists(self, order_id: str) -> bool:
        return order_id in self._orders

    def create(
        self,
        order_id: str,
        items: list[OrderItem],
        reservation_id: str,
        allocations: list[HoldAllocation],
    ) -> OrderRecord:
        if order_id in self._orders:
            raise ValueError(f"order already exists: {order_id}")
        record = OrderRecord(
            order_id=order_id,
            items=list(items),
            status=OrderStatus.RESERVED,
            reservation_id=reservation_id,
            allocations=list(allocations),
        )
        self._orders[order_id] = record
        return record

    def get(self, order_id: str) -> OrderRecord:
        if order_id not in self._orders:
            raise KeyError(f"unknown order: {order_id}")
        return self._orders[order_id]

    def set_status(self, order_id: str, status: OrderStatus) -> None:
        self.get(order_id).status = status
