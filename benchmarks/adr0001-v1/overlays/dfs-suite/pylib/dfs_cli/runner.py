"""`dfs-cli run [target]` — the one command an agent must remember.

Two hard rules keep this honest:

* the test engine is locked to an array template (``shell=False``), so a "target" can only
  ever be a path, never a command;
* a green exit code with zero executed test cases is a failure, because that is precisely
  how an agent accidentally ships a fake green.
"""
from __future__ import annotations

import datetime
import os
import pathlib
import re
import subprocess
import sys

from .common import gitops
from .config import Config, ConfigError, engine_for, load_config
from .state import acceptance_key, record_pass

TAIL_LINES = 40
_FORBIDDEN_TARGET_CHARS = frozenset(";|&$><`\n\r\t")


class RunError(Exception):
    """The run could not be set up; carries the exact next action for the agent."""

    def __init__(self, message: str, hint: str) -> None:
        super().__init__(message)
        self.message = message
        self.hint = hint


def _now() -> str:
    return datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds")


def _check_target_syntax(target: str) -> None:
    hint = "[NEXT] pass a path that exists in the repo, e.g. `dfs-cli run tests/test_api.py`."
    if not target or target.startswith("-"):
        raise RunError(f"invalid target {target!r}: expected a test file, directory, or package path", hint)
    if any(char in _FORBIDDEN_TARGET_CHARS for char in target):
        raise RunError(
            f"refusing target {target!r}: shell metacharacters are not allowed; pass a plain path", hint
        )


def _resolve_repo_target(root: pathlib.Path, target: str, fs_part: str) -> tuple[pathlib.Path, pathlib.PurePosixPath]:
    hint = "[NEXT] pass a path that exists in the repo, e.g. `dfs-cli run tests/test_api.py`."
    root_resolved = root.resolve()
    try:
        candidate = (root_resolved / fs_part).resolve()
        rel = candidate.relative_to(root_resolved)
    except ValueError as exc:
        raise RunError(f"refusing target {target!r}: outside the repository root", hint) from exc
    except OSError as exc:
        raise RunError(f"target {target!r} is not a valid path relative to {root}", hint) from exc
    if not candidate.exists():
        raise RunError(f"target {target!r} does not exist relative to {root}", hint)
    return candidate, pathlib.PurePosixPath(rel.as_posix())


def validate_target(root: pathlib.Path, target: str) -> str:
    """Accept only an existing path inside the repository; reject anything that looks like a command."""
    _check_target_syntax(target)
    _candidate, rel = _resolve_repo_target(root, target, target)
    return rel.as_posix()


def _normalize_go_target(root: pathlib.Path, target: str) -> str:
    """Normalize a Go target across POSIX/Windows separators, `...` wildcards, and `.go` files."""
    _check_target_syntax(target)
    raw = target.replace("\\", "/")
    raw_stripped = raw.rstrip("/") or "/"
    if raw_stripped in ("...", "./..."):
        is_recursive = True
        fs_part = "."
    elif raw_stripped.endswith("/..."):
        is_recursive = True
        fs_part = raw_stripped[:-4] or "/"
    else:
        is_recursive = False
        fs_part = raw_stripped

    candidate, rel = _resolve_repo_target(root, target, fs_part)
    if is_recursive and not candidate.is_dir():
        raise RunError(
            f"target {target!r} is not a directory",
            "[NEXT] pass a directory with `/...`, e.g. `dfs-cli run internal/memory/...`.",
        )
    if not is_recursive and candidate.is_file() and candidate.suffix == ".go":
        rel = rel.parent

    rel_posix = rel.as_posix()
    if rel_posix == ".":
        return "./..." if is_recursive else "."
    return f"./{rel_posix}/..." if is_recursive else f"./{rel_posix}"


def _go_test_argv(command: tuple[str, ...], normalized_target: str) -> list[str]:
    """Replace `./...` in a Go test command with `normalized_target`, or append if absent."""
    replaced = False
    argv: list[str] = []
    for token in command:
        if token == "./...":
            argv.append(normalized_target)
            replaced = True
        else:
            argv.append(token)
    if not replaced:
        argv.append(normalized_target)
    return argv


def _changed_test_targets(root: pathlib.Path, cfg: Config) -> list[str]:
    """Derive a fast layer from the diff: changed test files only, for pytest-style engines."""
    if cfg.engine != "pytest":
        return []
    entries = gitops.status_entries(root) or []
    targets: list[str] = []
    for _code, rel in entries:
        name = pathlib.PurePosixPath(rel).name
        if name.startswith("test_") or name.endswith("_test.py") or rel.startswith(("tests/", "test/")):
            if rel.endswith(".py") and (root / rel).is_file():
                targets.append(rel)
    return sorted(dict.fromkeys(targets))[:5]


def _plan(cfg: Config, root: pathlib.Path, target: str | None) -> tuple[list[str], str, bool]:
    """Choose the argv template, its human-readable label, and whether it records a full-suite receipt."""
    if target:
        if cfg.engine == "go":
            label = _normalize_go_target(root, target)
            return _go_test_argv(cfg.test_command, label), label, label == "./..."
        label = validate_target(root, target)
        return [*cfg.test_command, label], label, False
    if cfg.fast_command:
        return list(cfg.fast_command), "fast", True
    derived = _changed_test_targets(root, cfg)
    if derived:
        return [*cfg.test_command, *derived], " ".join(derived), True
    return list(cfg.test_command), "all", True


def _spawn_env(argv: list[str], root: pathlib.Path) -> dict[str, str] | None:
    """Include `src/` on PYTHONPATH for pytest runs in src-layout repositories."""
    if engine_for(argv) != "pytest":
        return None
    src = root / "src"
    if not src.is_dir():
        return None
    src_dir = os.path.realpath(src)
    src_norm = os.path.normcase(src_dir)
    existing = os.environ.get("PYTHONPATH", "")
    for entry in existing.split(os.pathsep):
        if not entry:
            continue
        resolved_entry = os.path.realpath(entry if os.path.isabs(entry) else root / entry)
        if os.path.normcase(resolved_entry) == src_norm:
            return None
    env = dict(os.environ)
    env["PYTHONPATH"] = f"{existing}{os.pathsep}{src_dir}" if existing else src_dir
    return env


def _spawn(argv: list[str], root: pathlib.Path) -> subprocess.CompletedProcess[str]:
    try:
        return subprocess.run(
            argv,
            cwd=str(root),
            env=_spawn_env(argv, root),
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            check=False,
        )
    except FileNotFoundError as exc:
        raise RunError(
            f"test engine '{argv[0]}' is not on PATH",
            "[NEXT] install it, or fix the configured command in .dfs.toml.",
        ) from exc
    except OSError as exc:
        raise RunError(
            f"could not start the test engine — {exc}",
            "[NEXT] fix the configured command in .dfs.toml and re-run.",
        ) from exc


def _empty_run_reason(engine: str, output: str) -> str | None:
    """Return a reason when the engine ran zero test cases, else None."""
    if engine == "pytest":
        if "no tests ran" in output:
            return "pytest collected nothing"
        passed = re.search(r"(\d+) passed", output)
        if passed and int(passed.group(1)) == 0:
            return "pytest reported 0 passed"
        if not passed and re.search(r"(\d+) (?:skipped|deselected|xfailed)", output):
            return "every collected test was skipped/deselected"
        return None
    if engine == "go":
        ok_lines = [ln for ln in output.splitlines() if ln.startswith("ok ")]
        if not ok_lines and "[no test files]" in output:
            return "go test found no test files"
        return None
    if engine == "node":
        if "no test specified" in output or re.search(r"^0 passing", output, re.M):
            return "node test runner reported 0 passing"
        return None
    for marker in ("no tests ran", "[no test files]", "0 passing", "Ran 0 tests"):
        if marker in output:
            return f"engine reported {marker!r}"
    return None


def _print_tail(text: str) -> None:
    lines = text.rstrip().splitlines()
    if not lines:
        return
    if len(lines) > TAIL_LINES:
        print(f"... ({len(lines) - TAIL_LINES} earlier line(s) omitted)")
        lines = lines[-TAIL_LINES:]
    for line in lines:
        print(line)


def _verify_and_record(root: pathlib.Path, proc: subprocess.CompletedProcess[str],
                       argv: list[str], label: str, initial_tree: str,
                       *, acceptance: bool, engine: str, record_receipt: bool = True) -> int:
    """Turn the engine result into a receipt or a two-line block."""
    invocation = "dfs-cli run" + ("" if label == "all" else f" {label}")
    combined = (proc.stdout or "") + (proc.stderr or "")
    _print_tail(combined)

    # Zero-case detection comes first: "no tests ran" is a different problem from "tests failed",
    # and pytest/unittest report it with a non-zero code that would otherwise mask the real cause.
    reason = _empty_run_reason(engine, combined)
    if reason:
        print(f"[BLOCK] run: zero test cases executed — {reason}.", file=sys.stderr)
        hint = "configure a command that runs real checks" if acceptance else "point the target at real tests"
        print(f"[NEXT] {hint}; an empty run is not a pass.", file=sys.stderr)
        return 1

    if proc.returncode != 0:
        print(f"[BLOCK] run: `{' '.join(argv)}` exited {proc.returncode}.", file=sys.stderr)
        print(f"[NEXT] fix the failure above, then re-run `{invocation}`.", file=sys.stderr)
        return 1

    final_tree = _snapshot(root)
    if final_tree != initial_tree:
        raise RunError(
            "worktree changed while tests were running; no new receipt was issued.",
            f"[NEXT] stop concurrent edits or tracked output writes, then re-run `{invocation}`.",
        )
    scope = "acceptance" if acceptance else label
    if not record_receipt:
        print(f"targeted pass (no stop-gate receipt): {scope} @ tree {initial_tree[:10]}")
        print(
            "[NEXT] run bare `dfs-cli run` (without a target path) before ending the turn"
            " to record the stop-gate receipt."
        )
        return 0
    accepted = acceptance_key(initial_tree, argv) if acceptance else ""
    record_pass(root, initial_tree, scope, _now(), accepted=accepted)
    prefix = "verified (repository)" if acceptance else "verified"
    print(f"{prefix}: {scope} @ tree {initial_tree[:10]}")
    return 0


def _snapshot(root: pathlib.Path) -> str:
    tree_hash = gitops.worktree_tree_hash(root)
    if not tree_hash:
        raise RunError(
            "cannot compute the worktree tree hash.",
            "[NEXT] check that `git add -A` / `git write-tree` work in this repo.",
        )
    return tree_hash


def _plan_acceptance(cfg: Config, target: str | None) -> tuple[list[str], str, bool]:
    if target is not None:
        raise RunError("--acceptance cannot be combined with a target.",
                       "[NEXT] run `dfs-cli run --acceptance` without a path.")
    if not cfg.acceptance_command:
        raise RunError("no repository acceptance command is configured.",
                       "[NEXT] configure `[tests] acceptance_command` in .dfs.toml.")
    return list(cfg.acceptance_command), "--acceptance", True


def run(root: pathlib.Path, target: str | None = None, *, acceptance: bool = False) -> int:
    """Execute the locked test template and issue a tree-hash receipt on success."""
    try:
        cfg = load_config(root)
    except ConfigError as exc:
        print(f"[BLOCK] run: cannot load .dfs.toml — {exc}", file=sys.stderr)
        print("[NEXT] fix .dfs.toml so it parses, then re-run `dfs-cli run`.", file=sys.stderr)
        return 1

    try:
        argv, label, record_receipt = (
            _plan_acceptance(cfg, target) if acceptance else _plan(cfg, root, target)
        )
        initial_tree = _snapshot(root)
        proc = _spawn(argv, root)
        engine = engine_for(argv) if acceptance else cfg.engine
        return _verify_and_record(
            root, proc, argv, label, initial_tree,
            acceptance=acceptance, engine=engine, record_receipt=record_receipt,
        )
    except RunError as exc:
        print(f"[BLOCK] run: {exc.message}", file=sys.stderr)
        print(exc.hint, file=sys.stderr)
        return 1
