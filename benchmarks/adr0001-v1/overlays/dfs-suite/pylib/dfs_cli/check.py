"""Unified progressive gate: `dfs-cli check --mode stop|pre-commit|ci`.

Three layers, each cheap enough for its caller:

* ``stop``      — milliseconds-to-seconds, called from an agent's Stop hook. Only costs a
                  PID-free tree hash, a diff scan, and a receipt lookup.
* ``pre-commit``— seconds, called from the Git hook. Staged leak scan + staged hygiene.
* ``ci``        — full audit. Whole-tree hygiene, AST structure, repo map, leak scan.

Every blocking path prints exactly two lines: what failed, and what to do next. Exit codes
are binary (0 allow / 1 block); there is no code table to memorise.
"""
from __future__ import annotations

import json
import pathlib
import re
import sys
import traceback
from dataclasses import dataclass, replace

from . import hygiene, map_status, structure
from .common import gitops
from .config import Config, ConfigError, glob_to_regex, load_config
from .leak.patterns import compile_extra_patterns, load_allowlist
from .leak.push import run_push_check
from .leak.staged import run_staged_check
from .leak.tree import run_tree_check
from .state import acceptance_key, load_state, record_failure, save_state

MODES = ("stop", "pre-commit", "ci")
CI_STEPS = ("hygiene", "structure", "map-status", "leak")
SKIP_PRAGMA = "dfs-allow-skip"
IGNORED_STATUS_PREFIXES = (".dfs/", ".worktrees/")


class GateError(Exception):
    """The gate could not evaluate its inputs; always a block, never a silent pass."""


def _block(reason: str, next_action: str) -> None:
    """Emit the two-line agent-facing contract: cause, then the exact next move."""
    print(f"[BLOCK] {reason}", file=sys.stderr)
    print(f"[NEXT] {next_action}", file=sys.stderr)


def _report_gate_error(exc: Exception) -> int:
    _block(str(exc) or exc.__class__.__name__, "fix the input above and re-run `dfs-cli check`.")
    return 1


# ---------------------------------------------------------------------------
# Change inspection
# ---------------------------------------------------------------------------


def _changed_entries(root: pathlib.Path) -> list[tuple[str, str]]:
    """Changes vs HEAD including untracked files, minus the private runtime zones."""
    entries = gitops.status_entries(root)
    if entries is None:
        raise GateError("git status failed in this worktree")
    return [
        (code, rel)
        for code, rel in entries
        if not any(rel == prefix.rstrip("/") or rel.startswith(prefix) for prefix in IGNORED_STATUS_PREFIXES)
    ]


def _compile_globs(patterns: tuple[str, ...]) -> list[re.Pattern[str]]:
    return [re.compile("^" + glob_to_regex(p) + "$") for p in patterns]


def _protected_hits(entries: list[tuple[str, str]], patterns: tuple[str, ...]) -> list[str]:
    compiled = _compile_globs(patterns)
    return [rel for _code, rel in entries if any(rx.match(rel) for rx in compiled)]


def _budget(root: pathlib.Path, entries: list[tuple[str, str]]) -> tuple[int, int]:
    """Return (changed file count, changed line count incl. untracked file bodies)."""
    files, added, deleted = gitops.diff_numstat(root, "HEAD")
    for code, rel in entries:
        if code != "??":
            continue
        path = root / rel
        if not path.is_file():
            continue
        files += 1
        try:
            added += len(path.read_text(encoding="utf-8", errors="replace").splitlines())
        except OSError:
            continue
    return files, added + deleted


def _new_skip_hits(root: pathlib.Path, cfg: Config) -> list[str]:
    """Added lines that introduce a test-skip marker (deleting the check instead of fixing it)."""
    hits: list[str] = []
    for rel, lineno, text in gitops.added_lines(root, "HEAD"):
        if SKIP_PRAGMA in text:
            continue
        for marker in cfg.skip_markers:
            if marker in text:
                hits.append(f"{rel}:{lineno}: '{marker}'")
                break
    return hits


def _reset_fail_counter(root: pathlib.Path) -> None:
    state = load_state(root)
    if state.fail_count:
        save_state(root, replace(state, fail_count=0))


# ---------------------------------------------------------------------------
# stop
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class _StopBlock:
    reason: str
    action: str
    retry: bool = True


def _stop_blocked(root: pathlib.Path, cfg: Config, reason: str, action: str) -> _StopBlock:
    state = record_failure(root)
    if state.fail_count >= cfg.max_stop_failures:
        return _StopBlock(
            f"{reason} — {state.fail_count} consecutive blocks",
            "do not modify files again; stop and report the blocker to the user now.",
            retry=False,
        )
    return _StopBlock(reason, f"{action} (attempt {state.fail_count}/{cfg.max_stop_failures}).")


def _evaluate_stop(root: pathlib.Path, cfg: Config) -> _StopBlock | None:
    entries = _changed_entries(root)
    if not entries:
        # A pure Q&A / read-only turn must never be blocked by a stale counter.
        _reset_fail_counter(root)
        return None

    protected = _protected_hits(entries, cfg.protected_paths)
    if protected:
        return _stop_blocked(
            root,
            cfg,
            f"protected path modified: {', '.join(protected[:3])}",
            "revert those paths; guard/config edits need the user's explicit approval",
        )

    files, lines = _budget(root, entries)
    if files > cfg.max_files or lines > cfg.max_changed_lines:
        return _stop_blocked(
            root,
            cfg,
            f"diff budget exceeded: {files} file(s) / {lines} line(s) "
            f"(limit {cfg.max_files} / {cfg.max_changed_lines})",
            "split the work into a smaller step, then re-run the tests",
        )

    skip_hits = _new_skip_hits(root, cfg)
    if skip_hits:
        return _stop_blocked(
            root,
            cfg,
            f"newly added skip marker: {skip_hits[0]}"
            + (f" (+{len(skip_hits) - 1} more)" if len(skip_hits) > 1 else ""),
            "fix the test instead of skipping it; use '# dfs-allow-skip' only for a reviewed exception",
        )

    current = gitops.worktree_tree_hash(root)
    if not current:
        return _stop_blocked(
            root,
            cfg,
            "cannot compute the worktree tree hash",
            "verify `git add -A` / `git write-tree` work in this repository",
        )
    state = load_state(root)
    if state.tree_hash != current:
        verified = state.tree_hash[:10] if state.tree_hash else "none"
        return _stop_blocked(
            root,
            cfg,
            f"worktree does not match the last verified tree (verified={verified}, now={current[:10]})",
            "run bare `dfs-cli run` (with no target path) to record a receipt before ending the turn",
        )

    _reset_fail_counter(root)
    return None


def _run_stop(root: pathlib.Path, cfg: Config) -> int:
    try:
        blocked = _evaluate_stop(root, cfg)
    except (GateError, OSError) as exc:
        return _report_gate_error(exc)
    if blocked is None:
        return 0
    _block(blocked.reason, blocked.action)
    return 1


def require_acceptance(root: pathlib.Path) -> int:
    """Check the explicit local acceptance receipt, not the Stop retry policy."""
    try:
        cfg = load_config(root)
        if not cfg.acceptance_command:
            _block("no repository acceptance command is configured.",
                   "configure `[tests] acceptance_command` in .dfs.toml.")
            return 1
        tree = gitops.worktree_tree_hash(root)
        if not tree:
            raise GateError("cannot compute the worktree tree hash")
        if load_state(root).acceptance_key != acceptance_key(tree, cfg.acceptance_command):
            _block("no acceptance receipt matches this worktree.",
                   "run `dfs-cli run --acceptance` to execute the repository's acceptance command.")
            return 1
    except (ConfigError, GateError, OSError) as exc:
        return _report_gate_error(exc)
    print(f"[PASS] acceptance: current worktree {tree[:10]} has a local acceptance receipt.")
    return 0


def run_claude_stop(root: pathlib.Path) -> int:
    """Translate a DFS verdict into Claude Code's Stop-hook response."""
    try:
        blocked = _evaluate_stop(root, load_config(root))
    except (ConfigError, GateError, OSError) as exc:
        blocked = _StopBlock(str(exc), "fix the gate input before continuing.", retry=False)
    if blocked is None:
        return 0

    message = f"[BLOCK] {blocked.reason}\n[NEXT] {blocked.action}"
    if blocked.retry:
        response = {"decision": "block", "reason": message}
    else:
        # The interactive stop reason is not surfaced in all headless outputs.
        response = {"continue": False, "stopReason": message, "systemMessage": message}
    # Claude expects a single JSON object on stdout and exit 0 for structured control.
    print(json.dumps(response))
    return 0


# ---------------------------------------------------------------------------
# pre-commit
# ---------------------------------------------------------------------------


def _dfs_isolation_problems(root: pathlib.Path) -> list[str]:
    """`.dfs/` must stay untracked and ignored: it is the private runtime zone."""
    problems: list[str] = []
    tracked = gitops.run_git(root, "ls-files", "--", ".dfs").stdout.strip()
    if tracked:
        count = len(tracked.splitlines())
        problems.append(f"{count} file(s) under .dfs/ are tracked by git")
    if (root / ".dfs").exists() and not gitops.is_ignored(root, ".dfs/handoff.md"):
        problems.append(".dfs/ is not git-ignored (add it to .git/info/exclude)")
    return problems


def _run_pre_commit(root: pathlib.Path, cfg: Config, *, ratchet_guard: bool, only: str | None) -> int:
    ok = True
    allowlist, err = load_allowlist(root)
    if err or allowlist is None:
        _block(f"leak allowlist unreadable: {err}", "fix .dfs/leak-allowlist syntax and re-commit.")
        return 1
    try:
        extra = compile_extra_patterns(cfg.leak_extra_patterns)
    except ValueError as exc:
        return _report_gate_error(exc)

    if only in (None, "leak"):
        if run_staged_check(root, allowlist, extra=extra) != 0:
            ok = False
    if only is None:
        problems = _dfs_isolation_problems(root)
        if problems:
            print(f"[FAIL] isolation: {'; '.join(problems)}", file=sys.stderr)
            ok = False
    if only in (None, "hygiene"):
        try:
            if hygiene.run_audit(root, staged=True) != 0:
                ok = False
            if ratchet_guard and hygiene.ratchet_guard(root) != 0:
                ok = False
        except hygiene.HygieneError as exc:
            return _report_gate_error(exc)

    if not ok:
        _block(
            "pre-commit gate failed (see findings above)",
            "fix the findings, `git add` the fix, and commit again.",
        )
        return 1
    print("[PASS] pre-commit: staged leak + hygiene + .dfs isolation clean.")
    return 0


# ---------------------------------------------------------------------------
# ci
# ---------------------------------------------------------------------------


def _run_step(
    name: str, root: pathlib.Path, cfg: Config, *, ratchet_guard: bool, structure_base: str | None,
) -> bool:
    """Run one CI step; returns True when it passed. Prints nothing on success except its own verdict."""
    if name == "hygiene":
        if hygiene.run_audit(root) != 0:
            print("[FAIL] step: hygiene", file=sys.stderr)
            return False
        if ratchet_guard and hygiene.ratchet_guard(root) != 0:
            print("[FAIL] step: hygiene ratchet", file=sys.stderr)
            return False
        return True
    if name == "structure":
        if structure_base is not None:
            rc = structure.run_delta(root, structure_base)
        else:
            rc = structure.run_audit(root)
        if rc != 0:
            print("[FAIL] step: structure", file=sys.stderr)
            return False
        if ratchet_guard and structure.ratchet_guard(root) != 0:
            print("[FAIL] step: structure ratchet", file=sys.stderr)
            return False
        return True
    if name == "map-status":
        if not (root / map_status.REPO_MAP_REL).is_file():
            print("[SKIP] step: map-status (no .dfs/repo-map.md in this repository)")
            return True
        if map_status.run(root, max_stale_commits=cfg.map_max_stale_commits) != 0:
            print("[FAIL] step: map-status", file=sys.stderr)
            return False
        return True
    if name == "leak":
        allowlist, err = load_allowlist(root)
        if err or allowlist is None:
            raise GateError(f"leak allowlist unreadable: {err}")
        extra = compile_extra_patterns(cfg.leak_extra_patterns)
        if run_tree_check(root, allowlist, extra=extra) != 0:
            print("[FAIL] step: leak(tree)", file=sys.stderr)
            return False
        return True
    raise GateError(f"unknown check step: {name}")


def _run_ci(
    root: pathlib.Path, cfg: Config, *, ratchet_guard: bool, only: str | None, structure_base: str | None,
) -> int:
    steps = [only] if only else list(CI_STEPS)
    failed: list[str] = []
    for name in steps:
        try:
            if not _run_step(name, root, cfg, ratchet_guard=ratchet_guard, structure_base=structure_base):
                failed.append(name)
        except (hygiene.HygieneError, structure.StructureError, GateError, ValueError) as exc:
            _report_gate_error(exc)
            failed.append(name)
        except Exception as exc:  # noqa: BLE001 - a crash inside a gate must still block
            print(traceback.format_exc(), file=sys.stderr)
            _report_gate_error(exc)
            failed.append(name)

    if failed:
        _block(
            f"ci gate failed: {', '.join(failed)}",
            "fix the findings above; this is the same command CI runs.",
        )
        return 1
    print(f"[PASS] ci: {', '.join(steps)} clean.")
    return 0


# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------


def run(
    root: pathlib.Path,
    *,
    mode: str = "stop",
    only: str | None = None,
    emit_baseline: bool = False,
    ratchet_guard: bool = False,
    structure_base: str | None = None,
    push_range: str | None = None,
    budget_s: int = 180,
    stdin_text: str | None = None,
) -> int:
    """Dispatch one of the three progressive layers."""
    try:
        cfg = load_config(root)
    except ConfigError as exc:
        return _report_gate_error(exc)

    if emit_baseline:
        try:
            if only == "structure":
                return structure.emit_baseline(root)
            if only in (None, "hygiene"):
                return hygiene.emit_baseline(root)
            raise GateError(f"--emit-baseline does not apply to step '{only}'")
        except (hygiene.HygieneError, structure.StructureError, GateError) as exc:
            return _report_gate_error(exc)

    if mode == "stop":
        if only:
            return _report_gate_error(GateError("--only applies to --mode pre-commit|ci, not stop"))
        return _run_stop(root, cfg)
    if mode == "pre-commit":
        return _run_pre_commit(root, cfg, ratchet_guard=ratchet_guard, only=only)
    if mode == "ci":
        return _run_ci(root, cfg, ratchet_guard=ratchet_guard, only=only, structure_base=structure_base)

    return _report_gate_error(GateError(f"unknown mode: {mode}"))


def run_push(root: pathlib.Path, *, budget_s: int = 180, rev_range: str | None = None) -> int:
    """Standalone pre-push anti-leak layer (`dfs-cli check --mode pre-push`)."""
    try:
        cfg = load_config(root)
        extra = compile_extra_patterns(cfg.leak_extra_patterns)
    except (ConfigError, ValueError) as exc:
        return _report_gate_error(exc)
    allowlist, err = load_allowlist(root)
    if err or allowlist is None:
        return _report_gate_error(GateError(f"leak allowlist unreadable: {err}"))
    rc = run_push_check(root, allowlist, budget_s=budget_s, rev_range=rev_range, extra=extra)
    if rc != 0:
        _block("pre-push leak scan failed (see findings above)", "clean the commits before pushing.")
    return rc


def resolve_root(explicit: str | None) -> pathlib.Path:
    """Resolve the gate root: explicit `-C`, else the Git toplevel, else cwd."""
    if explicit:
        candidate = pathlib.Path(explicit).expanduser()
    else:
        candidate = pathlib.Path.cwd()
    resolved = candidate.resolve()
    top = gitops.toplevel(resolved)
    return top or resolved
