"""Shared Git inspection and configuration helpers."""
from __future__ import annotations

import os
import pathlib
import subprocess
import tempfile


def run_git(target: pathlib.Path, *args: str, input_text: str | None = None) -> subprocess.CompletedProcess[str]:
    """Run git in `target` using UTF-8 decoding with replacement."""
    return subprocess.run(
        ["git", "-C", str(target), *args],
        input=input_text,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        check=False,
    )


def run_git_bytes(target: pathlib.Path, *args: str) -> subprocess.CompletedProcess[bytes]:
    return subprocess.run(
        ["git", "-C", str(target), *args],
        capture_output=True,
        check=False,
    )


def toplevel(target: pathlib.Path) -> pathlib.Path | None:
    """Return resolved Git repository root containing `target`, or None."""
    proc = run_git(target, "rev-parse", "--show-toplevel")
    if proc.returncode != 0 or not proc.stdout.strip():
        return None
    try:
        return pathlib.Path(proc.stdout.strip()).resolve()
    except OSError:
        return None


def git_dir(target: pathlib.Path) -> pathlib.Path | None:
    """Return resolved absolute git directory for `target`, or None."""
    proc = run_git(target, "rev-parse", "--path-format=absolute", "--git-dir")
    if proc.returncode != 0 or not proc.stdout.strip():
        # Older Git releases lack --path-format; --absolute-git-dir is the stable fallback.
        proc = run_git(target, "rev-parse", "--absolute-git-dir")
    if proc.returncode != 0 or not proc.stdout.strip():
        return None
    try:
        return pathlib.Path(proc.stdout.strip()).resolve()
    except OSError:
        return None


def current_branch(target: pathlib.Path) -> str | None:
    """Return current branch name, or None on detached HEAD / non-repo."""
    proc = run_git(target, "branch", "--show-current")
    if proc.returncode != 0:
        return None
    return proc.stdout.strip() or None


DETACHED_LABEL = "DETACHED"
_DETACHED_ALIASES = frozenset({"DETACHED", "HEAD", "(DETACHED)"})


def branch_label(target: pathlib.Path) -> str:
    """Return the current branch name, or `DETACHED` on a detached HEAD / non-repo."""
    return current_branch(target) or DETACHED_LABEL


def is_detached_label(value: str | None) -> bool:
    """True when `value` is one of the accepted detached-HEAD spellings."""
    return str(value or "").strip().upper() in _DETACHED_ALIASES


def branch_labels_match(left: str | None, right: str | None) -> bool:
    """Compare branch labels, treating detached-HEAD synonyms as equal."""
    if str(left or "").strip() == str(right or "").strip():
        return True
    return is_detached_label(left) and is_detached_label(right)


def head_sha(target: pathlib.Path) -> str | None:
    """Return full 40-char HEAD commit SHA, or None if repo has no commits."""
    proc = run_git(target, "rev-parse", "HEAD")
    if proc.returncode != 0:
        return None
    val = proc.stdout.strip()
    return val if len(val) >= 7 else None


def is_tracked(target: pathlib.Path, rel: str) -> bool:
    """True when `rel` is tracked in the Git index."""
    return run_git(target, "ls-files", "--error-unmatch", "--", rel).returncode == 0


def is_ignored(target: pathlib.Path, rel: str) -> bool:
    """True when Git ignores `rel` via `.gitignore`, `.git/info/exclude`, or global excludes."""
    return run_git(target, "check-ignore", "-q", "--", rel).returncode == 0


def hooks_path(target: pathlib.Path) -> str | None:
    """Return configured `core.hooksPath`, or None if unset."""
    proc = run_git(target, "config", "--get", "core.hooksPath")
    val = proc.stdout.strip()
    return val or None


def set_hooks_path(target: pathlib.Path, value: str, *, backup_key: str, previous: str | None) -> bool:
    """Set local `core.hooksPath` and record previous value if any."""
    if previous:
        run_git(target, "config", "--local", backup_key, previous)
    else:
        run_git(target, "config", "--local", "--unset", backup_key)
    return run_git(target, "config", "--local", "core.hooksPath", value).returncode == 0


def index_mode(target: pathlib.Path, rel: str) -> str | None:
    """Return Git index mode (`100755`/`100644`) for `rel`, or None if untracked."""
    proc = run_git(target, "ls-files", "-s", "--", rel)
    lines = proc.stdout.strip().splitlines()
    if not lines:
        return None
    return lines[0].split(maxsplit=1)[0]


def record_exec_bit(target: pathlib.Path, rel: str) -> str | None:
    """Ensure executable bit `100755` is stored in the Git index on Windows."""
    if index_mode(target, rel) is None:
        return None
    run_git(target, "update-index", "--chmod=+x", "--", rel)
    return index_mode(target, rel)


def cleanliness(target: pathlib.Path) -> tuple[str, str, str]:
    """Return `(status --porcelain, diff, diff --cached --name-only)`."""
    return (
        run_git(target, "status", "--porcelain").stdout.strip(),
        run_git(target, "diff").stdout.strip(),
        run_git(target, "diff", "--cached", "--name-only").stdout.strip(),
    )


def dirty_files(target: pathlib.Path, *, ignore_prefixes: tuple[str, ...] = (".dfs/",)) -> tuple[list[str] | None, str | None]:
    """Return normalized dirty/untracked paths excluding private runtime prefixes."""
    proc = run_git(target, "status", "--porcelain", "-uall")
    if proc.returncode != 0:
        return None, (proc.stderr or proc.stdout or "git status failed").strip()
    result: list[str] = []
    for raw in proc.stdout.splitlines():
        if len(raw) < 4:
            continue
        rel = raw[3:].strip()
        if " -> " in rel:
            rel = rel.split(" -> ", 1)[1].strip()
        rel = rel.strip('"').replace("\\", "/")
        while rel.startswith("./"):
            rel = rel[2:]
        if not rel:
            continue
        if any(rel == p.rstrip("/") or rel.startswith(p) for p in ignore_prefixes):
            continue
        result.append(rel)
    return result, None


def status_entries(target: pathlib.Path) -> list[tuple[str, str]] | None:
    """Return `(status_code, path)` for every change vs HEAD, including untracked files.

    `None` means Git itself failed — the caller must fail closed instead of treating an
    unreadable worktree as clean.
    """
    proc = run_git(target, "status", "--porcelain", "-uall")
    if proc.returncode != 0:
        return None
    entries: list[tuple[str, str]] = []
    for raw in proc.stdout.splitlines():
        if len(raw) < 4:
            continue
        code = raw[:2].strip() or raw[:2]
        rel = raw[3:].strip()
        if " -> " in rel:
            rel = rel.split(" -> ", 1)[1].strip()
        rel = rel.strip('"').replace("\\", "/")
        while rel.startswith("./"):
            rel = rel[2:]
        if rel:
            entries.append((code, rel))
    return entries


def diff_numstat(target: pathlib.Path, rev: str = "HEAD") -> tuple[int, int, int]:
    """Return `(changed_files, added_lines, deleted_lines)` for `rev..worktree`."""
    proc = run_git(target, "diff", "--numstat", rev)
    if proc.returncode != 0:
        proc = run_git(target, "diff", "--numstat", "--cached")
    if proc.returncode != 0:
        return 0, 0, 0
    files = added = deleted = 0
    for line in proc.stdout.splitlines():
        parts = line.split("\t")
        if len(parts) < 3:
            continue
        files += 1
        if parts[0].isdigit():
            added += int(parts[0])
        if parts[1].isdigit():
            deleted += int(parts[1])
    return files, added, deleted


def _consume_diff_line(raw: str, cursor: dict[str, object], out: list[tuple[str, int, str]]) -> None:
    """Advance the (current file, next line number) cursor by one `--unified=0` diff line."""
    if raw.startswith("+++ b/"):
        cursor["file"] = raw[6:]
        return
    if raw.startswith("+++ "):
        cursor["file"] = ""
        return
    if raw.startswith("@@"):
        head = raw.split("+", 1)
        num = head[1].split(" ", 1)[0].split(",", 1)[0] if len(head) == 2 else ""
        cursor["line"] = int(num) if num.isdigit() else 0
        return
    if raw.startswith("+") and cursor["file"]:
        out.append((str(cursor["file"]), int(cursor["line"]), raw[1:]))
        cursor["line"] = int(cursor["line"]) + 1


def _parse_added_lines(diff_text: str) -> list[tuple[str, int, str]]:
    """Parse a `--unified=0` diff into `(path, lineno, text)` for added lines."""
    out: list[tuple[str, int, str]] = []
    cursor: dict[str, object] = {"file": "", "line": 0}
    for raw in diff_text.splitlines():
        _consume_diff_line(raw, cursor, out)
    return out


def _untracked_lines(target: pathlib.Path, entries: list[tuple[str, str]]) -> list[tuple[str, int, str]]:
    out: list[tuple[str, int, str]] = []
    for code, rel in entries:
        path = target / rel
        if code != "??" or not path.is_file():
            continue
        try:
            text = path.read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue
        out.extend((rel, lineno, line) for lineno, line in enumerate(text.splitlines(), 1))
    return out


def added_lines(target: pathlib.Path, rev: str = "HEAD") -> list[tuple[str, int, str]]:
    """Return `(path, lineno, text)` for lines added vs `rev` (unified=0 diff).

    Untracked files are reported in full, because "not yet in Git" is exactly the state
    in which a skipped test can slip in unnoticed.
    """
    proc = run_git(target, "diff", "--no-color", "--unified=0", "--no-renames", rev)
    tracked = _parse_added_lines(proc.stdout) if proc.returncode == 0 else []
    return tracked + _untracked_lines(target, status_entries(target) or [])


def worktree_tree_hash(target: pathlib.Path) -> str | None:
    """Hash the full worktree (tracked + untracked, ignored files excluded).

    Uses a throwaway `GIT_INDEX_FILE` so the user's real index is never touched. The temp
    path must NOT be pre-created: Git refuses a zero-byte index ("smaller than expected"),
    so the file is only ever created by `git add` itself.
    """
    with tempfile.TemporaryDirectory(prefix="dfs-index-") as tmp_dir:
        index_path = pathlib.Path(tmp_dir) / "index"
        env = os.environ.copy()
        env["GIT_INDEX_FILE"] = str(index_path)
        add = subprocess.run(
            ["git", "-C", str(target), "add", "-A"],
            env=env,
            capture_output=True,
            check=False,
        )
        if add.returncode != 0:
            return None
        written = subprocess.run(
            ["git", "-C", str(target), "write-tree"],
            env=env,
            capture_output=True,
            check=False,
        )
        if written.returncode != 0:
            return None
        tree = written.stdout.decode("utf-8", "replace").strip()
        return tree or None
