from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class Money:
    """Immutable integer-cent monetary amount."""

    cents: int
    currency: str = "USD"

    def __post_init__(self) -> None:
        if type(self.cents) is not int:
            raise TypeError(f"cents must be int, got {type(self.cents).__name__}")
        if not self.currency or self.currency != self.currency.upper():
            raise ValueError(f"invalid currency code: {self.currency!r}")

    def _require_same_currency(self, other: Money) -> None:
        if self.currency != other.currency:
            raise ValueError(f"currency mismatch: {self.currency} vs {other.currency}")

    def __add__(self, other: Money) -> Money:
        self._require_same_currency(other)
        return Money(self.cents + other.cents, self.currency)

    def __sub__(self, other: Money) -> Money:
        self._require_same_currency(other)
        return Money(self.cents - other.cents, self.currency)

    def __neg__(self) -> Money:
        return Money(-self.cents, self.currency)

    def is_positive(self) -> bool:
        return self.cents > 0

    def is_negative(self) -> bool:
        return self.cents < 0

    def is_zero(self) -> bool:
        return self.cents == 0

    @classmethod
    def zero(cls, currency: str = "USD") -> Money:
        return cls(0, currency)


def round_half_up(numerator: int, denominator: int) -> int:
    """Divide integer numerator by positive denominator, rounding half away from zero."""
    if denominator <= 0:
        raise ValueError("denominator must be positive")
    sign = -1 if numerator < 0 else 1
    abs_num = abs(numerator)
    quotient, remainder = divmod(abs_num, denominator)
    if remainder * 2 >= denominator:
        quotient += 1
    return sign * quotient


def allocate_proportional(total: Money, weights: list[int]) -> list[Money]:
    """Split total cents proportionally across positive/non-negative weights.

    Uses the largest-remainder method so the sum of returned amounts always
    equals ``total.cents`` exactly, even for negative totals (credits).
    """
    if not weights:
        raise ValueError("weights must not be empty")
    if any(w < 0 for w in weights):
        raise ValueError("weights must be non-negative")
    weight_sum = sum(weights)
    if weight_sum == 0:
        raise ValueError("sum of weights must be positive")
    sign = -1 if total.cents < 0 else 1
    abs_total = abs(total.cents)
    shares: list[int] = []
    remainders: list[tuple[int, int]] = []
    for idx, weight in enumerate(weights):
        numerator = abs_total * weight
        base, rem = divmod(numerator, weight_sum)
        shares.append(base)
        remainders.append((rem, -idx))
    leftover = abs_total - sum(shares)
    remainders.sort(reverse=True)
    for _, neg_idx in remainders[:leftover]:
        shares[-neg_idx] += 1
    return [Money(sign * s, total.currency) for s in shares]
