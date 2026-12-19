import json
from io import StringIO

from exporter import export


def test_csv():
    out = StringIO()
    src = StringIO('\ufeffid,text\r\n1,"a,\r\n""b"""\r\n2,\ufeffok\r\n', newline="")
    assert export(src, out) == 2
    assert not src.closed
    assert list(map(json.loads, out.getvalue().splitlines())) == [
        {"id": "1", "text": 'a,\r\n"b"'}, {"id": "2", "text": "\ufeffok"}]


def test_formula_policy():
    for enabled in (True, False):
        out = StringIO()
        values = ["=x", "+3", "-5", "@y", " @", "'=x", ""]
        export(["=key,b\n"] + [v + ",z\n" for v in values], out, neutralize=enabled)
        assert [json.loads(line)["=key"] for line in out.getvalue().splitlines()] == [
            ("'" + v if enabled and i < 4 else v) for i, v in enumerate(values)]


def test_no_read_ahead():
    out = StringIO()

    def lines():
        yield "x\n"
        for i in range(100):
            yield f"{i}\n"
            assert out.getvalue().endswith("\n")
            assert json.loads(out.getvalue().splitlines()[-1]) == {"x": str(i)}

    assert export(lines(), out) == 100
