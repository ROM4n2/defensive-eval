"""Read committed files without checking out or executing repository content."""
from __future__ import annotations

import subprocess
from collections.abc import Callable
from io import BytesIO
from pathlib import Path

from .gitops import run_git, run_git_bytes


class SnapshotError(Exception):
    """Git could not provide a complete snapshot."""


def resolve_commit(root: Path, ref: str) -> str:
    result = run_git(root, "rev-parse", "--verify", "--end-of-options", f"{ref}^{{commit}}")
    if result.returncode != 0:
        raise SnapshotError(f"cannot resolve Git revision {ref!r}; fetch the required commit(s)")
    return result.stdout.strip()


def _read_blobs(root: Path, oids: set[bytes]) -> dict[bytes, bytes]:
    if not oids:
        return {}
    ordered = sorted(oids)
    result = subprocess.run(
        ["git", "-C", str(root), "cat-file", "--batch"],
        input=b"\n".join(ordered) + b"\n", capture_output=True, check=False,
    )
    if result.returncode != 0:
        raise SnapshotError("git cat-file failed while reading structure snapshot")
    stream = BytesIO(result.stdout)
    blobs = {}
    for oid in ordered:
        header = stream.readline().split()
        if len(header) != 3 or header[:2] != [oid, b"blob"]:
            raise SnapshotError(f"structure snapshot is missing Git blob {oid.decode('ascii')}")
        size = int(header[2])
        data = stream.read(size)
        if len(data) != size or stream.read(1) != b"\n":
            raise SnapshotError("truncated Git blob in structure snapshot")
        blobs[oid] = data
    return blobs


def require_ancestor(root: Path, base: str, head: str) -> None:
    if run_git(root, "merge-base", "--is-ancestor", base, head).returncode != 0:
        raise SnapshotError("structure base is not an available ancestor of HEAD; fetch history or use the PR merge base")


def read_snapshot(root: Path, sha: str, include: Callable[[str], bool]) -> dict[str, tuple[bytes, bytes]]:
    """Read selected Git blobs by object ID, without touching the checkout or index."""
    result = run_git_bytes(root, "ls-tree", "-rz", "--full-tree", sha)
    if result.returncode != 0:
        raise SnapshotError(f"cannot read Git tree {sha}")
    paths = {}
    for entry in result.stdout.split(b"\0"):
        if not entry:
            continue
        meta, name = entry.split(b"\t", 1)
        mode, kind, oid = meta.split()
        rel = name.decode("utf-8", errors="surrogateescape")
        if kind == b"blob" and include(rel):
            paths[rel] = (mode, oid)
    blobs = _read_blobs(root, {oid for _, oid in paths.values()})
    return {rel: (mode, blobs[oid]) for rel, (mode, oid) in paths.items()}
