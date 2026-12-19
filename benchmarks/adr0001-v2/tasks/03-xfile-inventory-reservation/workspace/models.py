from __future__ import annotations

from dataclasses import dataclass, field
from enum import Enum


class InsufficientStockError(RuntimeError):
    """Raised when combined available stock cannot fulfill an order request."""


class ReservationExpiredError(RuntimeError):
    """Raised when attempting to confirm a reservation whose TTL has elapsed."""


class OrderStatus(Enum):
    RESERVED = "reserved"
    CONFIRMED = "confirmed"
    CANCELLED = "cancelled"
    EXPIRED = "expired"


@dataclass(frozen=True)
class OrderItem:
    sku: str
    quantity: int

    def __post_init__(self) -> None:
        if not self.sku:
            raise ValueError("sku must not be empty")
        if type(self.quantity) is not int or self.quantity <= 0:
            raise ValueError("quantity must be a positive integer")


@dataclass(frozen=True)
class HoldAllocation:
    warehouse_id: str
    sku: str
    quantity: int


@dataclass
class Reservation:
    reservation_id: str
    order_id: str
    allocations: list[HoldAllocation]
    created_at: float
    expires_at: float
    released: bool = False
    consumed: bool = False


@dataclass
class OrderRecord:
    order_id: str
    items: list[OrderItem]
    status: OrderStatus
    reservation_id: str
    allocations: list[HoldAllocation] = field(default_factory=list)
