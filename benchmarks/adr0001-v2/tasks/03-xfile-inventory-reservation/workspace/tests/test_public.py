from models import OrderItem, OrderStatus
from service import InventoryService
from warehouse import WarehouseRegistry


def _make_service():
    now = [0.0]
    wh = WarehouseRegistry()
    wh.add_warehouse("east")
    wh.add_warehouse("west")
    wh.set_stock("east", "sku-a", 10)
    wh.set_stock("west", "sku-b", 5)
    return InventoryService(wh, lambda: now[0]), wh, now


def test_single_sku_reserve_and_confirm():
    svc, wh, _ = _make_service()
    order = svc.reserve_order("o-1", [OrderItem("sku-a", 3)], ttl_seconds=60)
    assert order.status is OrderStatus.RESERVED
    assert svc.available_stock("sku-a") == 7
    assert svc.confirm_order("o-1") is True
    assert svc.get_order("o-1").status is OrderStatus.CONFIRMED
    assert wh.on_hand_in("east", "sku-a") == 7
    assert wh.reserved_in("east", "sku-a") == 0


def test_multi_sku_reserve_spans_warehouses():
    svc, wh, _ = _make_service()
    wh.set_stock("west", "sku-a", 5)
    order = svc.reserve_order("o-2", [OrderItem("sku-a", 12), OrderItem("sku-b", 2)], ttl_seconds=60)
    assert len(order.allocations) == 3
    assert svc.available_stock("sku-a") == 3
    assert svc.available_stock("sku-b") == 3


def test_cancel_single_warehouse_order():
    svc, wh, _ = _make_service()
    svc.reserve_order("o-3", [OrderItem("sku-a", 4)], ttl_seconds=60)
    assert svc.cancel_order("o-3") is True
    assert svc.get_order("o-3").status is OrderStatus.CANCELLED
    assert svc.available_stock("sku-a") == 10
    assert wh.reserved_in("east", "sku-a") == 0


def test_available_stock_unknown_sku_is_zero():
    svc, _, _ = _make_service()
    assert svc.available_stock("nonexistent") == 0
