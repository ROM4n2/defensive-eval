from __future__ import annotations

from dataclasses import dataclass

from models import HoldAllocation, InsufficientStockError


@dataclass
class StockBucket:
    on_hand: int = 0
    reserved: int = 0

    @property
    def available(self) -> int:
        return self.on_hand - self.reserved


class WarehouseRegistry:
    """Tracks per-warehouse on-hand and reserved inventory across SKUs."""

    def __init__(self, warehouse_order: list[str] | None = None) -> None:
        self._warehouses: dict[str, dict[str, StockBucket]] = {}
        self._order: list[str] = list(warehouse_order or [])

    def add_warehouse(self, warehouse_id: str) -> None:
        if warehouse_id not in self._warehouses:
            self._warehouses[warehouse_id] = {}
            self._order.append(warehouse_id)

    def set_stock(self, warehouse_id: str, sku: str, quantity: int) -> None:
        if quantity < 0:
            raise ValueError("stock quantity must be non-negative")
        if warehouse_id not in self._warehouses:
            self.add_warehouse(warehouse_id)
        bucket = self._warehouses[warehouse_id].setdefault(sku, StockBucket())
        if quantity < bucket.reserved:
            raise ValueError("on_hand cannot drop below reserved")
        bucket.on_hand = quantity

    def _bucket(self, warehouse_id: str, sku: str) -> StockBucket:
        if warehouse_id not in self._warehouses:
            raise KeyError(f"unknown warehouse: {warehouse_id}")
        return self._warehouses[warehouse_id].setdefault(sku, StockBucket())

    def warehouse_ids(self) -> list[str]:
        return list(self._order)

    def available_in(self, warehouse_id: str, sku: str) -> int:
        if warehouse_id not in self._warehouses:
            return 0
        bucket = self._warehouses[warehouse_id].get(sku)
        return bucket.available if bucket is not None else 0

    def available_total(self, sku: str) -> int:
        return sum(self.available_in(wh, sku) for wh in self._order)

    def reserved_in(self, warehouse_id: str, sku: str) -> int:
        if warehouse_id not in self._warehouses:
            return 0
        bucket = self._warehouses[warehouse_id].get(sku)
        return bucket.reserved if bucket is not None else 0

    def on_hand_in(self, warehouse_id: str, sku: str) -> int:
        if warehouse_id not in self._warehouses:
            return 0
        bucket = self._warehouses[warehouse_id].get(sku)
        return bucket.on_hand if bucket is not None else 0

    def reserve_sku(self, sku: str, quantity: int) -> list[HoldAllocation]:
        """Allocate quantity across warehouses in deterministic registration order."""
        if self.available_total(sku) < quantity:
            raise InsufficientStockError(f"insufficient stock for sku={sku} need={quantity}")
        remaining = quantity
        allocs: list[HoldAllocation] = []
        for wh in self._order:
            if remaining == 0:
                break
            avail = self.available_in(wh, sku)
            if avail <= 0:
                continue
            take = min(avail, remaining)
            self._bucket(wh, sku).reserved += take
            allocs.append(HoldAllocation(warehouse_id=wh, sku=sku, quantity=take))
            remaining -= take
        return allocs

    def release_allocations(self, allocations: list[HoldAllocation], default_warehouse: str | None = None) -> None:
        for alloc in allocations:
            wh = default_warehouse if default_warehouse is not None else alloc.warehouse_id
            bucket = self._bucket(wh, alloc.sku)
            bucket.reserved = max(0, bucket.reserved - alloc.quantity)

    def commit_allocations(self, allocations: list[HoldAllocation]) -> None:
        for alloc in allocations:
            bucket = self._bucket(alloc.warehouse_id, alloc.sku)
            bucket.reserved -= alloc.quantity
            bucket.on_hand -= alloc.quantity
