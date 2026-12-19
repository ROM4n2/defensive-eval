"""Staged pre-commit anti-leak layer (`dfs-cli check --mode pre-commit`)."""
from __future__ import annotations

import pathlib
import re
import subprocess
import sys

from ..common.gitops import run_git
from .patterns import (
    Allowlist,
    detect_magic_header,
    is_private_path,
    is_sensitive_filename,
    scan_text_line,
)


def _staged_paths(root: pathlib.Path) -> list[str] | None:
    proc = subprocess.run(
        ["git", "-C", str(root), "diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR"],
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        return None
    return [raw.decode("utf-8", errors="replace") for raw in proc.stdout.split(b"\x00") if raw]


def _read_staged_blobs(root: pathlib.Path, paths: list[str]) -> dict[str, bytes] | None:
    if not paths:
        return {}
    request = ("\n".join(f":{p}" for p in paths) + "\n").encode("utf-8")
    proc = subprocess.run(
        ["git", "-C", str(root), "cat-file", "--batch"],
        input=request,
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        return None
    out = proc.stdout
    blobs: dict[str, bytes] = {}
    pos = 0
    for rel in paths:
        nl = out.find(b"\n", pos)
        if nl < 0:
            break
        header = out[pos:nl].decode("utf-8", errors="replace").split()
        pos = nl + 1
        if len(header) < 3:
            continue
        size = int(header[2])
        blobs[rel] = out[pos : pos + size]
        pos += size + 1
    return blobs


def _lf_pinned_scripts(root: pathlib.Path, paths: list[str]) -> set[str]:
    candidates = [p for p in paths if p.startswith(".githooks/") or p.endswith((".sh", ".bash"))]
    if not candidates:
        return set()
    payload = ("\0".join(candidates) + "\0").encode("utf-8")
    proc = subprocess.run(
        ["git", "-C", str(root), "check-attr", "--stdin", "-z", "eol"],
        input=payload,
        capture_output=True,
        check=False,
    )
    pinned: set[str] = {p for p in candidates if p.startswith(".githooks/")}
    if proc.returncode != 0:
        return pinned
    parts = proc.stdout.split(b"\x00")
    for idx in range(0, len(parts) - 2, 3):
        p = parts[idx].decode("utf-8", errors="replace")
        val = parts[idx + 2].decode("utf-8", errors="replace")
        if val == "lf":
            pinned.add(p)
    return pinned


def _scan_one_path(
    root: pathlib.Path,
    rel: str,
    blob: bytes,
    allowlist: Allowlist,
    lf_scripts: set[str],
    extra: tuple[re.Pattern[str], ...],
) -> list[str]:
    """Findings for a single staged path (path-level rules first, then blob content)."""
    findings: list[str] = []
    if is_private_path(rel):
        return [f"[PRIVATE] {rel}: private runtime/vault path must not be committed"]
    if is_sensitive_filename(rel):
        findings.append(f"[NAME] {rel}: sensitive credential or key file")

    if rel in lf_scripts:
        disk = root / rel
        if disk.is_file() and b"\r" in disk.read_bytes():
            findings.append(f"[EOL] {rel}: CRLF in executable hook/script (must be LF)")

    magic = detect_magic_header(rel, blob[:64])
    if magic:
        findings.append(f"[MAGIC] {rel}: {magic}")
        return findings
    if b"\x00" in blob[:8192]:
        return findings

    text = blob.decode("utf-8", errors="replace")
    for lineno, line in enumerate(text.splitlines(), 1):
        hit = scan_text_line(line, allowlist, extra)
        if hit:
            tag, label = hit
            findings.append(f"[{tag}] {rel}:{lineno}: {label}")
    return findings


def run_staged_check(
    root: pathlib.Path, allowlist: Allowlist, *, extra: tuple[re.Pattern[str], ...] = ()
) -> int:
    """Scan staged paths and blobs for secrets, private zones, magic headers, EOL, and host paths."""
    if run_git(root, "rev-parse", "--is-inside-work-tree").returncode != 0:
        print(f"[BLOCK] leak(staged): not a git repository: {root}", file=sys.stderr)
        print("[NEXT] run this inside a Git working tree.", file=sys.stderr)
        return 1

    paths = _staged_paths(root)
    if paths is None:
        print("[BLOCK] leak(staged): could not enumerate staged paths.", file=sys.stderr)
        print("[NEXT] check `git status` health, then re-run the gate.", file=sys.stderr)
        return 1
    if not paths:
        print("[PASS] leak(staged): 0 staged files.")
        return 0

    blobs = _read_staged_blobs(root, paths)
    if blobs is None:
        print("[BLOCK] leak(staged): could not read staged blobs (git cat-file --batch).", file=sys.stderr)
        print("[NEXT] re-run after `git add` completes; if it persists, inspect the index.", file=sys.stderr)
        return 1

    findings: list[str] = []
    lf_scripts = _lf_pinned_scripts(root, paths)
    for rel in paths:
        if allowlist.path_exempt(rel):
            continue
        findings.extend(_scan_one_path(root, rel, blobs.get(rel, b""), allowlist, lf_scripts, extra))

    if findings:
        print(f"[BLOCK] leak(staged): {len(findings)} finding(s) in staged blobs:", file=sys.stderr)
        for item in findings[:100]:
            print(f"  - {item}", file=sys.stderr)
        if len(findings) > 100:
            print(f"  ... ({len(findings)} total findings; showing first 100)", file=sys.stderr)
        print(
            "[NEXT] remove the sensitive content, or add '# dfs-leak-ignore' / a .dfs/leak-allowlist entry.",
            file=sys.stderr,
        )
        return 1

    print(f"[PASS] leak(staged): verified {len(paths)} staged file(s).")
    return 0
