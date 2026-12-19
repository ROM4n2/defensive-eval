from datetime import date

from billing import BillingEngine
from catalog import Account, Coupon, Plan
from ledger import Ledger
from money import Money
from proration import build_proration_lines, prorated_amount


def test_leap_year_february_and_march_proration():
    plan_total = Money(10000)
    # 2024 is a leap year: Feb has 29 days; 15 days left from Feb 15 to Mar 1.
    feb = prorated_amount(plan_total, date(2024, 2, 15), date(2024, 2, 1), date(2024, 3, 1))
    assert feb == Money(5172)
    # March has 31 days; 10 days left from Mar 22 to Apr 1.
    mar = prorated_amount(plan_total, date(2024, 3, 22), date(2024, 3, 1), date(2024, 4, 1))
    assert mar == Money(3226)


def test_multiseat_allocation_has_zero_penny_drift():
    plan = Plan("pro", "Pro", Money(333))  # 3 seats = 999
    charge_lines = build_proration_lines(
        plan, 3, date(2024, 2, 10), date(2024, 2, 1), date(2024, 3, 1), is_credit=False
    )
    expected_charge = prorated_amount(plan.period_total(3), date(2024, 2, 10), date(2024, 2, 1), date(2024, 3, 1))
    assert len(charge_lines) == 3
    assert sum(line.amount.cents for line in charge_lines) == expected_charge.cents

    credit_lines = build_proration_lines(
        plan, 3, date(2024, 2, 10), date(2024, 2, 1), date(2024, 3, 1), is_credit=True
    )
    assert sum(line.amount.cents for line in credit_lines) == -expected_charge.cents
    # Remainders stay within 1 cent of each other.
    amounts = [line.amount.cents for line in charge_lines]
    assert max(amounts) - min(amounts) <= 1


def test_percent_coupon_applies_only_to_net_positive_subtotal():
    ledger = Ledger("USD")
    engine = BillingEngine(ledger)
    account = Account("acct-10", tax_rate_bps=1000)
    old_plan = Plan("basic", "Basic", Money(6000))
    new_plan = Plan("pro", "Pro", Money(9000))
    coupon = Coupon("PCT20", "percent", 2000)
    # 15 of 30 days: credit -3000, charge +4500 => net subtotal +1500.
    inv = engine.change_plan(
        account, old_plan, 1, new_plan, 1,
        change_date=date(2025, 4, 16),
        period_start=date(2025, 4, 1),
        period_end=date(2025, 5, 1),
        coupon=coupon,
    )
    assert inv.subtotal == Money(1500)
    assert inv.discount == Money(300)  # 20% of 1500, NOT of 3000+4500
    assert inv.tax == Money(120)  # 10% of (1500 - 300)
    assert inv.total == Money(1320)
    assert inv.credit_balance_added == Money(0)
    assert ledger.is_balanced()


def test_fixed_coupon_capped_and_tax_exempt_upgrade():
    ledger = Ledger("USD")
    engine = BillingEngine(ledger)
    account = Account("acct-11", tax_rate_bps=800, tax_exempt=True)
    old_plan = Plan("basic", "Basic", Money(2000))
    new_plan = Plan("pro", "Pro", Money(5000))
    inv = engine.change_plan(
        account, old_plan, 1, new_plan, 1,
        change_date=date(2025, 4, 16),
        period_start=date(2025, 4, 1),
        period_end=date(2025, 5, 1),
        coupon=Coupon("FLAT99", "fixed", 9900),
    )
    assert inv.subtotal == Money(1500)
    assert inv.discount == Money(1500)
    assert inv.tax == Money(0)
    assert inv.total == Money(0)
    assert inv.credit_balance_added == Money(0)

    # Also verify tax_exempt with no coupon on upgrade.
    inv2 = engine.change_plan(
        account, old_plan, 1, new_plan, 1,
        change_date=date(2025, 4, 16),
        period_start=date(2025, 4, 1),
        period_end=date(2025, 5, 1),
    )
    assert inv2.subtotal == Money(1500)
    assert inv2.tax == Money(0)
    assert inv2.total == Money(1500)
    assert ledger.is_balanced()


def test_downgrade_credit_ignores_coupon_and_balances_ledger():
    ledger = Ledger("USD")
    engine = BillingEngine(ledger)
    account = Account("acct-12", tax_rate_bps=1000)
    big_plan = Plan("enterprise", "Enterprise", Money(12000))
    small_plan = Plan("basic", "Basic", Money(3000))
    engine.generate_renewal(account, big_plan, seats=1)
    inv = engine.change_plan(
        account, big_plan, 1, small_plan, 1,
        change_date=date(2025, 4, 16),
        period_start=date(2025, 4, 1),
        period_end=date(2025, 5, 1),
        coupon=Coupon("PCT50", "percent", 5000),
    )
    assert inv.subtotal == Money(-4500)
    assert inv.discount == Money(0)
    assert inv.tax == Money(0)
    assert inv.total == Money(-4500)
    assert inv.credit_balance_added == Money(4500)
    assert ledger.is_balanced()
    assert ledger.balance_of("customer_credit_balance") == Money(-4500)
    assert ledger.total_debits() == ledger.total_credits()
