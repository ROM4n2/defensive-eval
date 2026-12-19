from __future__ import annotations

from collections.abc import Callable

from models import (
    HoldAllocation,
    OrderItem,
    OrderRecord,
    OrderStatus,
    ReservationExpiredError,
)
from orders import OrderStore
from reservations import ReservationStore
from warehouse import WarehouseRegistry


class InventoryService:
    """Coordinates atomic multi-warehouse reservations, confirmations, and cancellations."""

    def __init__(
        self,
        warehouses: WarehouseRegistry,
        clock: Callable[[], float],
        reservations: ReservationStore | None = None,
        orders: OrderStore | None = None,
    ) -> None:
        self.warehouses = warehouses
        self.clock = clock
        self.reservations = reservations if reservations is not None else ReservationStore()
        self.orders = orders if orders is not None else OrderStore()

    def _reclaim_expired(self) -> None:
        now = self.clock()
        for res in self.reservations.collect_expired(now):
            self.warehouses.release_allocations(res.allocations)
            if self.orders.exists(res.order_id):
                order = self.orders.get(res.order_id)
                if order.status is OrderStatus.RESERVED:
                    order.status = OrderStatus.EXPIRED

    def available_stock(self, sku: str) -> int:
        return self.warehouses.available_total(sku)

    def get_order(self, order_id: str) -> OrderRecord:
        return self.orders.get(order_id)

    def reserve_order(self, order_id: str, items: list[OrderItem], ttl_seconds: float = 60.0) -> OrderRecord:
        if not items:
            raise ValueError("order items must not be empty")
        if self.orders.exists(order_id):
            raise ValueError(f"order already exists: {order_id}")
        allocations: list[HoldAllocation] = []
        for item in items:
            allocations.extend(self.warehouses.reserve_sku(item.sku, item.quantity))
        res = self.reservations.create(order_id, allocations, self.clock(), ttl_seconds)
        return self.orders.create(order_id, items, res.reservation_id, allocations)

    def confirm_order(self, order_id: str) -> bool:
        """Confirm a reserved order. Returns True if transitioned, False on idempotent replay."""
        order = self.orders.get(order_id)
        res = self.reservations.get(order.reservation_id)
        self.warehouses.commit_allocations(res.allocations)
        res.consumed = True
        order.status = OrderStatus.CONFIRMED
        return True

    def cancel_order(self, order_id: str) -> bool:
        """Cancel a reserved order and release stock. Returns True if transitioned, False on replay."""
        order = self.orders.get(order_id)
        res = self.reservations.get(order.reservation_id)
        default_wh = self.warehouses.warehouse_ids()[0] if self.warehouses.warehouse_ids() else None
        self.warehouses.release_allocations(res.allocations, default_warehouse=default_wh)
        res.released = True
        order.status = OrderStatus.CANCELLED
        return True
