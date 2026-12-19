from __future__ import annotations

from dataclasses import dataclass
from typing import Literal

from money import Money


@dataclass(frozen=True)
class Plan:
    """Subscription plan billed per seat per billing period."""

    code: str
    name: str
    unit_price: Money
    taxable: bool = True

    def __post_init__(self) -> None:
        if not self.code:
            raise ValueError("plan code must not be empty")
        if self.unit_price.cents < 0:
            raise ValueError("unit_price must be non-negative")

    def period_total(self, seats: int) -> Money:
        if seats < 1:
            raise ValueError("seats must be >= 1")
        return Money(self.unit_price.cents * seats, self.unit_price.currency)


@dataclass(frozen=True)
class Coupon:
    """Discount coupon applied either as a percentage basis points or fixed cents."""

    code: str
    kind: Literal["percent", "fixed"]
    value: int

    def __post_init__(self) -> None:
        if not self.code:
            raise ValueError("coupon code must not be empty")
        if self.kind not in ("percent", "fixed"):
            raise ValueError(f"unsupported coupon kind: {self.kind!r}")
        if self.value < 0:
            raise ValueError("coupon value must be non-negative")
        if self.kind == "percent" and self.value > 10000:
            raise ValueError("percent coupon basis points must be <= 10000")


@dataclass(frozen=True)
class Account:
    """Customer billing account."""

    account_id: str
    tax_rate_bps: int = 0
    tax_exempt: bool = False
    currency: str = "USD"

    def __post_init__(self) -> None:
        if not self.account_id:
            raise ValueError("account_id must not be empty")
        if not 0 <= self.tax_rate_bps <= 5000:
            raise ValueError("tax_rate_bps must be within 0..5000")


@dataclass(frozen=True)
class InvoiceLine:
    """Single line item on an invoice."""

    kind: Literal["charge", "credit", "discount", "tax"]
    description: str
    amount: Money
    seat_index: int | None = None


@dataclass(frozen=True)
class Invoice:
    """Resulting invoice produced by billing operations."""

    account_id: str
    currency: str
    lines: tuple[InvoiceLine, ...]
    subtotal: Money
    discount: Money
    tax: Money
    total: Money
    credit_balance_added: Money
