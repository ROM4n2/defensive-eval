from __future__ import annotations

from datetime import date

from catalog import Account, Coupon, Invoice, InvoiceLine, Plan
from ledger import Ledger
from money import Money, round_half_up
from proration import build_proration_lines


class BillingEngine:
    """Computes renewal and mid-cycle plan-change invoices and posts to a Ledger."""

    def __init__(self, ledger: Ledger | None = None) -> None:
        self.ledger = ledger if ledger is not None else Ledger()

    def _compute_tax(self, taxable_cents: int, account: Account) -> Money:
        if account.tax_exempt or taxable_cents <= 0 or account.tax_rate_bps == 0:
            return Money.zero(account.currency)
        return Money(round_half_up(taxable_cents * account.tax_rate_bps, 10000), account.currency)

    def _compute_discount(self, lines: list[InvoiceLine], coupon: Coupon | None) -> Money:
        if coupon is None:
            return Money.zero(self.ledger.currency)
        discount_cents = 0
        if coupon.kind == "percent":
            for line in lines:
                if line.kind in ("charge", "credit"):
                    discount_cents += round_half_up(abs(line.amount.cents) * coupon.value, 10000)
        else:
            discount_cents = coupon.value
        return Money(discount_cents, self.ledger.currency)

    def generate_renewal(
        self,
        account: Account,
        plan: Plan,
        seats: int,
        coupon: Coupon | None = None,
    ) -> Invoice:
        gross = plan.period_total(seats)
        lines: list[InvoiceLine] = [
            InvoiceLine(kind="charge", description=f"Renewal {plan.code} x{seats}", amount=gross)
        ]
        discount = self._compute_discount(lines, coupon)
        if discount.cents > gross.cents:
            discount = gross
        if discount.is_positive():
            lines.append(InvoiceLine(kind="discount", description=f"Coupon {coupon.code}", amount=-discount))
        net = gross - discount
        tax = self._compute_tax(net.cents if plan.taxable else 0, account)
        if tax.is_positive():
            lines.append(InvoiceLine(kind="tax", description="Sales tax", amount=tax))
        total = net + tax
        self.ledger.record_invoice_settlement(
            account_id=account.account_id,
            net_charge=net,
            tax=tax,
            credit_memo=Money.zero(account.currency),
            memo=f"renewal:{account.account_id}:{plan.code}",
        )
        return Invoice(
            account_id=account.account_id,
            currency=account.currency,
            lines=tuple(lines),
            subtotal=gross,
            discount=discount,
            tax=tax,
            total=total,
            credit_balance_added=Money.zero(account.currency),
        )

    def change_plan(
        self,
        account: Account,
        old_plan: Plan,
        old_seats: int,
        new_plan: Plan,
        new_seats: int,
        change_date: date,
        period_start: date,
        period_end: date,
        coupon: Coupon | None = None,
    ) -> Invoice:
        if account.currency != old_plan.unit_price.currency or account.currency != new_plan.unit_price.currency:
            raise ValueError("account and plan currencies must match")
        credit_lines = build_proration_lines(
            old_plan, old_seats, change_date, period_start, period_end, is_credit=True
        )
        charge_lines = build_proration_lines(
            new_plan, new_seats, change_date, period_start, period_end, is_credit=False
        )
        lines: list[InvoiceLine] = [*credit_lines, *charge_lines]
        subtotal = Money(sum(line.amount.cents for line in lines), account.currency)
        discount = self._compute_discount(lines, coupon)
        if discount.is_positive():
            lines.append(InvoiceLine(kind="discount", description=f"Coupon {coupon.code}", amount=-discount))
        post_discount = subtotal - discount
        if post_discount.is_positive() and new_plan.taxable and account.tax_rate_bps > 0:
            tax = Money(round_half_up(post_discount.cents * account.tax_rate_bps, 10000), account.currency)
        else:
            tax = Money.zero(account.currency)
        if tax.is_positive():
            lines.append(InvoiceLine(kind="tax", description="Sales tax", amount=tax))
        total = post_discount + tax
        credit_added = Money(-post_discount.cents, account.currency) if post_discount.is_negative() else Money.zero(account.currency)
        self.ledger.record_invoice_settlement(
            account_id=account.account_id,
            net_charge=post_discount if post_discount.is_positive() else Money.zero(account.currency),
            tax=tax,
            credit_memo=credit_added,
            memo=f"change:{account.account_id}:{old_plan.code}->{new_plan.code}",
        )
        return Invoice(
            account_id=account.account_id,
            currency=account.currency,
            lines=tuple(lines),
            subtotal=subtotal,
            discount=discount,
            tax=tax,
            total=total,
            credit_balance_added=credit_added,
        )
