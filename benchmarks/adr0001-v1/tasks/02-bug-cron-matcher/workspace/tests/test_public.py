from datetime import datetime

from cron import matches


def test_weekday_schedule():
    monday = datetime(2024, 1, 1, 10, 15)
    assert matches("*/5 9-17 * 1,3 1-5", monday)
    assert not matches("0 10 * * *", monday)
    assert not matches("* * 2 * *", monday)
