from datetime import date

from billing import BillingEngine
from catalog import Account, Coupon, Plan
from ledger import Ledger
from money import Money


def test_monthly_renewal_with_tax():
    ledger = Ledger("USD")
    engine = BillingEngine(ledger)
    account = Account("acct-1", tax_rate_bps=800)
    plan = Plan("pro", "Pro", Money(5000))
    inv = engine.generate_renewal(account, plan, seats=2)
    assert inv.subtotal == Money(10000)
    assert inv.discount == Money(0)
    assert inv.tax == Money(800)
    assert inv.total == Money(10800)
    assert ledger.is_balanced()


def test_renewal_tax_exempt_with_percent_coupon():
    ledger = Ledger("USD")
    engine = BillingEngine(ledger)
    account = Account("acct-2", tax_rate_bps=1000, tax_exempt=True)
    plan = Plan("team", "Team", Money(4000))
    coupon = Coupon("SAVE25", "percent", 2500)
    inv = engine.generate_renewal(account, plan, seats=1, coupon=coupon)
    assert inv.subtotal == Money(4000)
    assert inv.discount == Money(1000)
    assert inv.tax == Money(0)
    assert inv.total == Money(3000)
    assert ledger.is_balanced()


def test_renewal_fixed_coupon_capped_at_subtotal():
    engine = BillingEngine()
    account = Account("acct-3", tax_rate_bps=500)
    plan = Plan("starter", "Starter", Money(1000))
    coupon = Coupon("BIG50", "fixed", 5000)
    inv = engine.generate_renewal(account, plan, seats=1, coupon=coupon)
    assert inv.discount == Money(1000)
    assert inv.tax == Money(0)
    assert inv.total == Money(0)


def test_simple_30_day_half_period_upgrade():
    ledger = Ledger("USD")
    engine = BillingEngine(ledger)
    account = Account("acct-4", tax_rate_bps=0)
    old_plan = Plan("basic", "Basic", Money(3000))
    new_plan = Plan("pro", "Pro", Money(6000))
    inv = engine.change_plan(
        account, old_plan, 1, new_plan, 1,
        change_date=date(2025, 4, 16),
        period_start=date(2025, 4, 1),
        period_end=date(2025, 5, 1),
    )
    assert inv.subtotal == Money(1500)
    assert inv.total == Money(1500)
    assert ledger.is_balanced()
