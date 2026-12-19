Customer billing reported multiple discrepancies on mid-cycle plan changes
(`BillingEngine.change_plan`) while regular monthly renewals remain accurate:

1. Prorated charges and credits drift by days and cents on 28/29/31-day billing
   cycles and multi-seat plan changes.
2. Coupons applied during mid-cycle changes over-discount invoices and can push
   positive upgrades negative.
3. Tax-exempt accounts are occasionally charged sales tax on mid-cycle upgrades.
4. After mid-cycle downgrades that result in a net credit, `Ledger.is_balanced()`
   returns `False`.

Repair the billing engine and its supporting modules without breaking existing
public APIs.

Required invariants:
- Proration ratio uses the exact calendar window `(period_end - change_date).days`
  over `(period_end - period_start).days`, rounded half away from zero to integer
  cents via `money.round_half_up`.
- Multi-seat proration lines (`build_proration_lines`) split the prorated signed
  total using `money.allocate_proportional` with equal weights so the sum of
  all returned per-seat lines equals the prorated plan total exactly.
- On `change_plan`, `subtotal` is the sum of all credit and charge lines
  (negative for a net downgrade). Coupons apply only when `subtotal > 0`:
  - `percent`: `round_half_up(subtotal.cents * coupon.value, 10000)` (never
    discount negative credit lines).
  - `fixed`: `min(coupon.value, subtotal.cents)`.
  - If `subtotal <= 0`, `discount` is zero.
- Sales tax on `change_plan` is computed on post-discount net positive subtotal
  (`round_half_up(post_discount.cents * account.tax_rate_bps, 10000)`) only when
  `new_plan.taxable` is true and `account.tax_exempt` is false; otherwise zero.
- On net downgrade credit (`post_discount < 0`), `total` equals `post_discount`,
  `credit_balance_added` equals `-post_discount`, and
  `Ledger.record_invoice_settlement` posts a balanced entry debiting
  `subscription_revenue` and crediting `customer_credit_balance` by
  `credit_memo`. `ledger.is_balanced()` must stay `True` across any sequence of
  renewals, upgrades, and downgrades.
