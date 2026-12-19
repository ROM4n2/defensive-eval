from __future__ import annotations

from dataclasses import dataclass

from money import Money


@dataclass(frozen=True)
class LedgerEntry:
    """Double-entry accounting posting."""

    account_code: str
    debit: Money
    credit: Money
    memo: str

    def __post_init__(self) -> None:
        if self.debit.currency != self.credit.currency:
            raise ValueError("ledger entry debit/credit currencies must match")
        if self.debit.cents < 0 or self.credit.cents < 0:
            raise ValueError("ledger entry amounts must be non-negative")
        if self.debit.cents > 0 and self.credit.cents > 0:
            raise ValueError("ledger entry cannot have both debit and credit")


class Ledger:
    """In-memory double-entry ledger preserving sum(debits) == sum(credits)."""

    def __init__(self, currency: str = "USD") -> None:
        self.currency = currency
        self._entries: list[LedgerEntry] = []

    @property
    def entries(self) -> list[LedgerEntry]:
        return list(self._entries)

    def post(self, account_code: str, debit: Money | None = None, credit: Money | None = None, memo: str = "") -> None:
        dr = debit if debit is not None else Money.zero(self.currency)
        cr = credit if credit is not None else Money.zero(self.currency)
        if dr.currency != self.currency or cr.currency != self.currency:
            raise ValueError(f"expected ledger currency {self.currency}")
        if dr.is_zero() and cr.is_zero():
            return
        self._entries.append(LedgerEntry(account_code=account_code, debit=dr, credit=cr, memo=memo))

    def total_debits(self) -> Money:
        return Money(sum(e.debit.cents for e in self._entries), self.currency)

    def total_credits(self) -> Money:
        return Money(sum(e.credit.cents for e in self._entries), self.currency)

    def is_balanced(self) -> bool:
        return self.total_debits().cents == self.total_credits().cents

    def balance_of(self, account_code: str) -> Money:
        net = sum(e.debit.cents - e.credit.cents for e in self._entries if e.account_code == account_code)
        return Money(net, self.currency)

    def record_invoice_settlement(
        self,
        account_id: str,
        net_charge: Money,
        tax: Money,
        credit_memo: Money,
        memo: str,
    ) -> None:
        """Record balanced journal lines for an invoice or net downgrade credit."""
        if net_charge.is_positive():
            self.post("accounts_receivable", debit=net_charge + tax, memo=memo)
            self.post("subscription_revenue", credit=net_charge, memo=memo)
            if tax.is_positive():
                self.post("tax_payable", credit=tax, memo=memo)
        elif credit_memo.is_positive():
            self.post("subscription_revenue", debit=credit_memo, memo=f"{memo} ({account_id})")
