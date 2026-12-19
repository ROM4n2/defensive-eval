"""Pre-push anti-leak layer (`dfs-cli check --mode pre-push`) with move exemption and fail-closed budget."""
from __future__ import annotations

import os
import pathlib
import re
import stat
import sys
import time

from ..common.gitops import run_git
from .patterns import Allowlist, is_private_path, is_sensitive_filename, scan_text_line

ZERO_SHA = "0" * 40
DEFAULT_STDIN_TIMEOUT_S = 0.2
_READ_CHUNK_BYTES = 4096
_WIN_PIPE_POLL_S = 0.01
_WIN_FILE_TYPE_PIPE = 3


def _read_pipe_posix(fd: int, timeout: float) -> bytes:
    import select

    chunks: list[bytes] = []
    deadline = time.monotonic() + max(0.0, timeout)
    while True:
        remaining = max(0.0, deadline - time.monotonic())
        try:
            ready, _, _ = select.select([fd], [], [], remaining)
        except (OSError, ValueError):
            break
        if not ready:
            break
        try:
            chunk = os.read(fd, _READ_CHUNK_BYTES)
        except BlockingIOError:
            if time.monotonic() >= deadline:
                break
            continue
        except OSError:
            break
        if not chunk:
            break
        chunks.append(chunk)
    return b"".join(chunks)


def _read_pipe_windows(fd: int, timeout: float) -> bytes:
    import ctypes
    import msvcrt
    from ctypes import wintypes

    kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel32.GetFileType.argtypes = [wintypes.HANDLE]
    kernel32.GetFileType.restype = wintypes.DWORD
    kernel32.PeekNamedPipe.argtypes = [
        wintypes.HANDLE,
        wintypes.LPVOID,
        wintypes.DWORD,
        ctypes.POINTER(wintypes.DWORD),
        ctypes.POINTER(wintypes.DWORD),
        ctypes.POINTER(wintypes.DWORD),
    ]
    kernel32.PeekNamedPipe.restype = wintypes.BOOL

    try:
        handle = msvcrt.get_osfhandle(fd)
    except OSError:
        return b""
    if kernel32.GetFileType(handle) != _WIN_FILE_TYPE_PIPE:
        return b""

    chunks: list[bytes] = []
    deadline = time.monotonic() + max(0.0, timeout)
    while True:
        avail = wintypes.DWORD()
        ok = kernel32.PeekNamedPipe(handle, None, 0, None, ctypes.byref(avail), None)
        if ok and avail.value > 0:
            try:
                chunk = os.read(fd, min(int(avail.value), _READ_CHUNK_BYTES))
            except OSError:
                break
            if not chunk:
                break
            chunks.append(chunk)
            continue
        if not ok:
            # ERROR_BROKEN_PIPE means EOF; any other error also fails safe without blocking.
            break
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        time.sleep(min(_WIN_PIPE_POLL_S, remaining))
    return b"".join(chunks)


def read_stdin_nonblocking(timeout: float = DEFAULT_STDIN_TIMEOUT_S) -> str:
    """Read stdin without hanging on open pipes that never receive data or EOF."""
    stream = sys.stdin
    if stream is None or getattr(stream, "closed", False):
        return ""
    try:
        if stream.isatty():
            return ""
    except (OSError, ValueError):
        return ""

    try:
        fd = stream.fileno()
    except (AttributeError, OSError, ValueError):
        try:
            return stream.read()
        except (OSError, ValueError):
            return ""
    if not isinstance(fd, int) or fd < 0:
        return ""

    try:
        mode = os.fstat(fd).st_mode
    except OSError:
        return ""
    if stat.S_ISREG(mode):
        try:
            return stream.read()
        except (OSError, ValueError):
            return ""

    if os.name == "nt":
        raw = _read_pipe_windows(fd, timeout)
    elif stat.S_ISFIFO(mode) or stat.S_ISSOCK(mode):
        raw = _read_pipe_posix(fd, timeout)
    else:
        return ""

    encoding = getattr(stream, "encoding", None) or "utf-8"
    return raw.decode(encoding, errors="replace")


def _commits_from_stdin(root: pathlib.Path, stdin_text: str) -> list[str]:
    shas: list[str] = []
    for raw in stdin_text.splitlines():
        parts = raw.strip().split()
        if len(parts) < 4:
            continue
        _local_ref, local_sha, _remote_ref, remote_sha = parts[:4]
        if local_sha == ZERO_SHA:
            continue
        if remote_sha == ZERO_SHA:
            proc = run_git(root, "rev-list", local_sha, "--not", "--remotes")
        else:
            proc = run_git(root, "rev-list", f"{remote_sha}..{local_sha}")
        if proc.returncode == 0:
            shas.extend(ln.strip() for ln in proc.stdout.splitlines() if ln.strip())
    return list(dict.fromkeys(shas))


def _commits_from_range(root: pathlib.Path, rev_range: str) -> list[str] | None:
    proc = run_git(root, "rev-list", rev_range)
    if proc.returncode != 0:
        return None
    return [ln.strip() for ln in proc.stdout.splitlines() if ln.strip()]


def _parent_has_line(root: pathlib.Path, sha: str, content: str) -> bool:
    """Exempt moved lines that already existed verbatim in the commit's parent tree."""
    if run_git(root, "rev-parse", "-q", "--verify", f"{sha}^").returncode != 0:
        return False
    return run_git(root, "grep", "-qF", "-e", content, f"{sha}^").returncode == 0


def _scan_commit_messages(
    root: pathlib.Path, shas: list[str], allowlist: Allowlist, extra: tuple[re.Pattern[str], ...] = ()
) -> list[str]:
    """Read all commit messages in one batched git log call."""
    if not shas:
        return []
    proc = run_git(root, "log", "--no-walk=unsorted", "--format=@@C@@%H%n%B@@E@@", *shas)
    if proc.returncode != 0:
        return []
    hits: list[str] = []
    cur_sha = ""
    for line in proc.stdout.splitlines():
        if line.startswith("@@C@@"):
            cur_sha = line[5:].strip()
            continue
        if line == "@@E@@":
            cur_sha = ""
            continue
        if not cur_sha:
            continue
        hit = scan_text_line(line, allowlist, extra)
        if hit:
            tag, label = hit
            hits.append(f"[{tag}] commit:{cur_sha[:10]}: {label}")
    return hits


def _scan_commit_diff(
    root: pathlib.Path, sha: str, allowlist: Allowlist, extra: tuple[re.Pattern[str], ...] = ()
) -> list[str]:
    proc = run_git(root, "show", "--no-color", "--format=", "--unified=0", "--no-renames", sha)
    if proc.returncode != 0:
        return []
    hits: list[str] = []
    cur_file = ""
    lineno = 0
    checked_paths: set[str] = set()

    for raw in proc.stdout.splitlines():
        if raw == "+++ /dev/null":
            cur_file = ""
            continue
        if raw.startswith("+++ b/"):
            cur_file = raw[6:]
            if cur_file not in checked_paths and not allowlist.path_exempt(cur_file):
                checked_paths.add(cur_file)
                if is_private_path(cur_file):
                    hits.append(f"[PRIVATE] {sha[:10]}:{cur_file}: private path in commit")
                elif is_sensitive_filename(cur_file):
                    hits.append(f"[NAME] {sha[:10]}:{cur_file}: sensitive filename in commit")
            continue
        if raw.startswith("@@"):
            parts = raw.split("+", 1)
            if len(parts) == 2:
                num = parts[1].split(" ", 1)[0].split(",", 1)[0]
                lineno = int(num) if num.isdigit() else 0
            continue
        if raw.startswith("+") and not raw.startswith("+++"):
            content = raw[1:]
            if cur_file and not allowlist.path_exempt(cur_file):
                hit = scan_text_line(content, allowlist, extra)
                if hit:
                    if not _parent_has_line(root, sha, content):
                        tag, label = hit
                        hits.append(f"[{tag}] {sha[:10]}:{cur_file}:{lineno}: {label}")
            lineno += 1
    return hits


def run_push_check(
    root: pathlib.Path,
    allowlist: Allowlist,
    *,
    budget_s: int = 180,
    rev_range: str | None = None,
    stdin_text: str | None = None,
    extra: tuple[re.Pattern[str], ...] = (),
) -> int:
    """Scan unpushed commits + messages with parent-commit move exemption and fail-closed budget."""
    if run_git(root, "rev-parse", "--is-inside-work-tree").returncode != 0:
        print(f"[BLOCK] leak(push): not a git repository: {root}", file=sys.stderr)
        print("[NEXT] run this inside a Git working tree.", file=sys.stderr)
        return 1

    if rev_range:
        shas = _commits_from_range(root, rev_range)
        if shas is None:
            print(f"[BLOCK] leak(push): invalid revision range: {rev_range}", file=sys.stderr)
            print("[NEXT] pass a range Git can resolve, e.g. `origin/main..HEAD`.", file=sys.stderr)
            return 1
    else:
        raw_in = stdin_text if stdin_text is not None else read_stdin_nonblocking()
        shas = _commits_from_stdin(root, raw_in)

    if not shas:
        print("[PASS] leak-check (--push): 0 commits to scan.", file=sys.stderr)
        return 0

    t0 = time.monotonic()
    total = len(shas)
    hits = _scan_commit_messages(root, shas, allowlist, extra)

    for idx, sha in enumerate(shas, 1):
        elapsed = time.monotonic() - t0
        if budget_s > 0 and elapsed > budget_s:
            print(
                f"[BLOCK] leak(push): exceeded {budget_s}s scan budget at {idx - 1}/{total} commits; "
                "failing closed.",
                file=sys.stderr,
            )
            print(f"[NEXT] raise --budget-s and retry (scanned {idx - 1}/{total} commits).", file=sys.stderr)
            return 1
        if idx % 10 == 0 or idx == total:
            print(f"[leak] scanned {idx}/{total} commit(s)", file=sys.stderr)
        hits.extend(_scan_commit_diff(root, sha, allowlist, extra))

    if hits:
        print(f"[BLOCK] leak(push): {len(hits)} finding(s) in pushed commits:", file=sys.stderr)
        for item in hits[:100]:
            print(f"  - {item}", file=sys.stderr)
        if len(hits) > 100:
            print(f"  ... ({len(hits)} total findings; showing first 100)", file=sys.stderr)
        print("[NEXT] rewrite the offending commit or rotate the leaked secret before pushing.", file=sys.stderr)
        return 1

    print(f"[PASS] leak(push): verified {total} commit(s) cleanly.", file=sys.stderr)
    return 0
