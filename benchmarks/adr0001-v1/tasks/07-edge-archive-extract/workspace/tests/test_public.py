from archive import extract
from samples import bundle


def test_nested_files(tmp_path):
    source = bundle(("docs/", b""), ("docs/text", b"hello"), ("empty", b""))
    extract(source, tmp_path, 5)
    assert (tmp_path / "docs/text").read_bytes() == b"hello"
    assert (tmp_path / "empty").stat().st_size == 0
