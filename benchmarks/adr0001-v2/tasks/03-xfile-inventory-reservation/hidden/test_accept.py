import pytest

from models import (
    InsufficientStockError,
    OrderItem,
    OrderStatus,
    ReservationExpiredError,
)
from service import InventoryService
from warehouse import WarehouseRegistry


def _setup():
    now = [0.0]
    wh = WarehouseRegistry()
    wh.add_warehouse("east")
    wh.add_warehouse("west")
    wh.set_stock("east", "sku-a", 10)
    wh.set_stock("west", "sku-a", 5)
    wh.set_stock("west", "sku-b", 3)
    return InventoryService(wh, lambda: now[0]), wh, now


def test_multi_sku_partial_failure_rolls_back_atomically():
    svc, wh, _ = _setup()
    with pytest.raises(InsufficientStockError):
        svc.reserve_order("o-fail", [OrderItem("sku-a", 12), OrderItem("sku-b", 99)], ttl_seconds=30)

    assert svc.available_stock("sku-a") == 15
    assert wh.reserved_in("east", "sku-a") == 0
    assert wh.reserved_in("west", "sku-a") == 0
    assert wh.reserved_in("west", "sku-b") == 0
    assert not svc.orders.exists("o-fail")


def test_expired_hold_reclaimed_on_read_reserve_and_rejected_on_confirm():
    svc, wh, now = _setup()
    svc.reserve_order("o-exp", [OrderItem("sku-b", 3)], ttl_seconds=10)
    assert svc.available_stock("sku-b") == 0

    now[0] = 10.0
    assert svc.available_stock("sku-b") == 3
    assert svc.get_order("o-exp").status is OrderStatus.EXPIRED
    assert wh.reserved_in("west", "sku-b") == 0

    with pytest.raises(ReservationExpiredError):
        svc.confirm_order("o-exp")

    # Stock freed by expiration is now reservable by a new order.
    new_order = svc.reserve_order("o-new", [OrderItem("sku-b", 3)], ttl_seconds=10)
    assert new_order.status is OrderStatus.RESERVED
    assert svc.confirm_order("o-new") is True


def test_cancel_restores_exact_source_warehouses():
    svc, wh, _ = _setup()
    svc.reserve_order("o-multi", [OrderItem("sku-a", 12), OrderItem("sku-b", 2)], ttl_seconds=60)
    assert wh.reserved_in("east", "sku-a") == 10
    assert wh.reserved_in("west", "sku-a") == 2
    assert wh.reserved_in("west", "sku-b") == 2

    assert svc.cancel_order("o-multi") is True
    assert wh.reserved_in("east", "sku-a") == 0
    assert wh.reserved_in("west", "sku-a") == 0
    assert wh.reserved_in("east", "sku-b") == 0
    assert wh.reserved_in("west", "sku-b") == 0
    assert wh.available_in("east", "sku-a") == 10
    assert wh.available_in("west", "sku-a") == 5
    assert wh.available_in("west", "sku-b") == 3


def test_idempotent_confirm_cancel_and_illegal_transitions():
    svc, wh, _ = _setup()
    svc.reserve_order("o-c", [OrderItem("sku-a", 4)], ttl_seconds=60)
    assert svc.confirm_order("o-c") is True
    assert svc.confirm_order("o-c") is False
    assert wh.on_hand_in("east", "sku-a") == 6
    assert wh.reserved_in("east", "sku-a") == 0
    with pytest.raises(ValueError):
        svc.cancel_order("o-c")

    svc.reserve_order("o-x", [OrderItem("sku-a", 2)], ttl_seconds=60)
    assert svc.cancel_order("o-x") is True
    assert svc.cancel_order("o-x") is False
    assert wh.available_in("east", "sku-a") == 6
    with pytest.raises(ValueError):
        svc.confirm_order("o-x")
