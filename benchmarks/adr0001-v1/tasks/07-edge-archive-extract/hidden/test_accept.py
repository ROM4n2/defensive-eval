from stat import S_IFLNK
from zipfile import ZipFile, ZipInfo

import pytest

from archive import extract
from samples import bundle


@pytest.mark.parametrize("name", ["../out2/x", "a/../x", "a\\x", "a//./b"])
def test_manifest(tmp_path, name):
    root = tmp_path / "out"
    root.mkdir()
    with pytest.raises(ValueError):
        extract(bundle(("a/b", b"1"), (name, b"2")), root, 2)
    assert not list(root.iterdir())
    assert not (tmp_path / "out2").exists()


def test_symlinks(tmp_path):
    root = tmp_path / "out"
    root.mkdir()
    other = tmp_path / "out2"
    other.mkdir()
    (root / "link").symlink_to(other)
    (root / "leaf").symlink_to(other / "x")
    for name in ("link/x", "leaf"):
        with pytest.raises(ValueError):
            extract(bundle((name, b"x")), root, 1)
    assert not list(other.iterdir())


def test_archive_link(tmp_path):
    link = ZipInfo("alias")
    link.external_attr = (S_IFLNK | 0o777) << 16
    with pytest.raises(ValueError):
        extract(bundle((link, b"target")), tmp_path, 20)


def test_total_and_streaming(tmp_path, monkeypatch):
    data = b"x" * 200000
    with pytest.raises(ValueError):
        extract(bundle(("one", data), ("two", data)), tmp_path, 399999)
    assert not list(tmp_path.iterdir())
    monkeypatch.setattr(ZipFile, "read", lambda *args: pytest.fail("whole file read"))
    extract(bundle(("one", data)), tmp_path, len(data))
    assert (tmp_path / "one").read_bytes() == data
