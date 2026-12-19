from __future__ import annotations

from datetime import date

from catalog import InvoiceLine, Plan
from money import Money, allocate_proportional

STANDARD_MONTH_DAYS = 30


def remaining_days(change_date: date, period_end: date) -> int:
    return (period_end - change_date).days


def prorated_amount(period_total: Money, change_date: date, period_start: date, period_end: date) -> Money:
    """Calculate prorated cents for the remaining [change_date, period_end) window."""
    if not (period_start <= change_date <= period_end):
        raise ValueError("change_date must fall within [period_start, period_end]")
    if period_end <= period_start:
        raise ValueError("period_end must be after period_start")
    rem = remaining_days(change_date, period_end)
    if rem == 0:
        return Money.zero(period_total.currency)
    raw = (period_total.cents * rem) // STANDARD_MONTH_DAYS
    return Money(raw, period_total.currency)


def build_proration_lines(
    plan: Plan,
    seats: int,
    change_date: date,
    period_start: date,
    period_end: date,
    *,
    is_credit: bool,
) -> list[InvoiceLine]:
    """Build per-seat prorated invoice lines whose sum equals the prorated plan total."""
    total = prorated_amount(plan.period_total(seats), change_date, period_start, period_end)
    signed_total = -total if is_credit else total
    if seats == 1:
        label = f"Unused {plan.code}" if is_credit else f"Remaining {plan.code}"
        kind = "credit" if is_credit else "charge"
        return [InvoiceLine(kind=kind, description=label, amount=signed_total, seat_index=0)]
    per_seat = signed_total.cents // seats
    lines: list[InvoiceLine] = []
    kind = "credit" if is_credit else "charge"
    for idx in range(seats):
        label = f"Unused {plan.code} seat {idx + 1}" if is_credit else f"Remaining {plan.code} seat {idx + 1}"
        lines.append(InvoiceLine(kind=kind, description=label, amount=Money(per_seat, total.currency), seat_index=idx))
    return lines
