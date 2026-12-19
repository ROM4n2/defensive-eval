from datetime import datetime

from cron import matches


def test_range_union():
    actual = [m for m in range(60)
              if matches("1,10-20/3,23-27/2 * * * *", datetime(2024, 1, 1, 0, m))]
    assert actual == [1, 10, 13, 16, 19, 23, 25, 27]
    assert matches("* * */2 */2 *", datetime(2024, 3, 3))


def test_sunday():
    sunday = datetime(2024, 1, 7)
    for field in ("7", "0", "5-7/2", "1,7"):
        assert matches("* * * * " + field, sunday)
    assert not matches("* * * * 4-7/2", sunday)


def test_calendar_logic():
    monday = datetime(2024, 1, 1)
    assert matches("* * 2 * 1", monday)
    assert matches("* * 1 * 2", monday)
    for expr in ("* * 2 * 3", "* * * * 2", "* * 2 * *", "* * 2 3 1", "1 * 1 * 2"):
        assert not matches(expr, monday)
