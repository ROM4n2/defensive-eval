from parser import load


def test_basic_overlay():
    assert load({"host": "local", "port": 80}, '{"host":"${HOST}"}',
                {"HOST": "example"}) == {"host": "example", "port": 80}
