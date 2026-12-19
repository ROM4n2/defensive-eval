Warehouse operations reported four inventory consistency bugs in
`InventoryService` across multi-warehouse orders:

1. When a multi-SKU order fails partway through because a later SKU lacks
   stock, earlier SKUs remain permanently reserved even though the order failed.
2. Expired reservations (`now >= expires_at`) are never reclaimed during stock
   checks or new reservations, and late `confirm_order` calls still commit
   expired holds.
3. Cancelling a multi-warehouse order releases all reserved quantity back to the
   first registered warehouse instead of each allocation's source warehouse.
4. Repeated `confirm_order` or `cancel_order` calls double-mutate inventory, and
   conflicting lifecycle transitions (`confirm` after `cancel`/`expired`, or
   `cancel` after `confirm`) are not rejected.

Repair the service and its supporting modules without breaking existing public
APIs.

Required invariants:
- `reserve_order` must reclaim expired holds first and be atomic across all
  items: if any SKU lacks stock (raise `InsufficientStockError`), all earlier
  allocations from that attempt are rolled back and no order or reservation is
  stored.
- `available_stock(sku)` and `get_order(order_id)` must reflect expired holds
  after reclaiming them when `now >= expires_at`.
- `confirm_order(order_id)`:
  - Reclaims expired holds first.
  - If status is already `CONFIRMED`, returns `False` without modifying stock.
  - If status is `EXPIRED` (or the hold has expired), ensures stock is released
    and raises `ReservationExpiredError`.
  - If status is `CANCELLED`, raises `ValueError`.
  - Otherwise commits each allocation from its recorded source warehouse, sets
    status to `CONFIRMED`, and returns `True`.
- `cancel_order(order_id)`:
  - Reclaims expired holds first.
  - If status is `CANCELLED` or `EXPIRED`, returns `False` without modifying
    stock.
  - If status is `CONFIRMED`, raises `ValueError`.
  - Otherwise releases each allocation back to its exact recorded source
    warehouse, sets status to `CANCELLED`, and returns `True`.
