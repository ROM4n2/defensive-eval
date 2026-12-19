from parser import load


def test_no_aliases_or_lost_siblings():
    base = {"app": {"db": {"a": 1, "b": 2}, "tags": [{"x": 3}]}}
    out = load(base, '{"app":{"db":{"a":4}}}', {})
    assert out["app"]["db"] == {"a": 4, "b": 2}
    out["app"]["tags"][0]["x"] = 8
    assert base == {"app": {"db": {"a": 1, "b": 2}, "tags": [{"x": 3}]}}
    assert load(base, "{}", {}) == base


def test_explicit_values():
    out = load(dict(a=1, b=True, c="old", d=[1], e=5),
               '{"a":0,"b":false,"c":"","d":[],"e":null}', {})
    assert out == dict(a=0, b=False, c="", d=[], e=None)
    assert out["b"] is False and type(out["a"]) is int


def test_nested_templates():
    base = {"${A}": ["x${A:-${B:-${C:-none}}}/${D}", "${Z:-ok}"]}
    assert load(base, "{}", {"A": "", "C": "val"}) == {"${A}": ["xval/", "ok"]}
    assert load(base, "{}", {"A": "${X}", "X": "bad"})["${A}"][0] == "x${X}/"
