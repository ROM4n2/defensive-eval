"""Whole-tree anti-leak scan used by `dfs-cli check --mode ci`."""
from __future__ import annotations

import pathlib
import re
import subprocess
import sys

from .patterns import (
    Allowlist,
    detect_magic_header,
    is_private_path,
    is_sensitive_filename,
    scan_text_line,
)


def _tracked_paths(root: pathlib.Path) -> list[str] | None:
    proc = subprocess.run(
        ["git", "-C", str(root), "ls-files", "-z"],
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        return None
    return [raw.decode("utf-8", errors="replace") for raw in proc.stdout.split(b"\x00") if raw]


def run_tree_check(
    root: pathlib.Path, allowlist: Allowlist, *, extra: tuple[re.Pattern[str], ...] = ()
) -> int:
    """Scan every tracked file on disk for secrets, private zones, magic headers, host paths."""
    paths = _tracked_paths(root)
    if paths is None:
        print(f"[BLOCK] leak(tree): not a git repository: {root}", file=sys.stderr)
        print("[NEXT] run `dfs-cli check --mode ci` inside a Git working tree.", file=sys.stderr)
        return 1

    findings: list[str] = []
    for rel in paths:
        if allowlist.path_exempt(rel):
            continue
        if is_private_path(rel):
            findings.append(f"[PRIVATE] {rel}: private runtime/vault path must not be tracked")
            continue
        if is_sensitive_filename(rel):
            findings.append(f"[NAME] {rel}: sensitive credential or key file")

        path = root / rel
        try:
            blob = path.read_bytes()
        except OSError:
            continue
        magic = detect_magic_header(rel, blob[:64])
        if magic:
            findings.append(f"[MAGIC] {rel}: {magic}")
            continue
        if b"\x00" in blob[:8192]:
            continue
        text = blob.decode("utf-8", errors="replace")
        for lineno, line in enumerate(text.splitlines(), 1):
            hit = scan_text_line(line, allowlist, extra)
            if hit:
                tag, label = hit
                findings.append(f"[{tag}] {rel}:{lineno}: {label}")

    if findings:
        print(f"[BLOCK] leak(tree): {len(findings)} finding(s) in tracked files:", file=sys.stderr)
        for item in findings[:100]:
            print(f"  - {item}", file=sys.stderr)
        if len(findings) > 100:
            print(f"  ... ({len(findings)} total findings; showing first 100)", file=sys.stderr)
        print("[NEXT] purge the content, rotate the secret, or add a narrow allowlist entry.", file=sys.stderr)
        return 1

    print(f"[PASS] leak(tree): verified {len(paths)} tracked file(s).")
    return 0
