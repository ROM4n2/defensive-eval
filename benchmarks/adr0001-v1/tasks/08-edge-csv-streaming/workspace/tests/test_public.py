import json
from io import StringIO

from exporter import export


def test_simple_rows():
    out = StringIO()
    assert export(StringIO("a,b\n1,02\n3,\n"), out) == 2
    assert list(map(json.loads, out.getvalue().splitlines())) == [
        {"a": "1", "b": "02"}, {"a": "3", "b": ""}]
    assert export([], out) == 0
