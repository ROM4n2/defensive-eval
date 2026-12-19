"""Install a Git hook overlay and optional thin project-local agent adapters."""
from __future__ import annotations

import importlib.resources as pkg_resources
import json
import os
import pathlib
import shutil
import sys

from .common import gitops
from .common.fsio import append_text, atomic_replace, write_bytes

HOOK_DIR_NAME = "dfs-hooks"
HOOK_TEMPLATE = "pre-commit-overlay.sh"
HOOKS_PATH_BACKUP_KEY = "dfs.hooksPathBackup"
UPSTREAM_CANDIDATES = (".githooks", ".husky")
# core.hooksPath redirects *every* hook, so the repo's own non-pre-commit hooks need a
# forwarder in the overlay directory or they would silently stop running.
FORWARDED_HOOKS = ("pre-push", "commit-msg", "prepare-commit-msg", "post-checkout",
                   "post-merge", "post-rewrite", "pre-rebase")
DFS_SCAFFOLD_MARKERS = ("repo-hook-version", "repo-gate-version")
PRIVATE_EXCLUDES = (".dfs/", ".worktrees/")
ATTRIBUTES_PIN = ".githooks/** text eol=lf"
LEGACY_STOP_HOOK_COMMAND = "dfs-cli check --mode stop"
STOP_HOOK_COMMAND = f"{LEGACY_STOP_HOOK_COMMAND} --claude-hook"
PI_EXTENSION = ".pi/extensions/dfs-cli.ts"
_PI_MANAGED_HEADER = b"// Managed by dfs-cli: Pi stop adapter"

STOP_HOOK_SNIPPET = (
    "{\n"
    '  "hooks": {\n'
    '    "Stop": [\n'
    '      {\n'
    '        "matcher": "",\n'
    '        "hooks": [\n'
    f'          {{"type": "command", "command": "{STOP_HOOK_COMMAND}"}}\n'
    "        ]\n"
    "      }\n"
    "    ]\n"
    "  }\n"
    "}\n"
)


class InstallError(Exception):
    """Installation cannot proceed; surfaced as a two-line blocking instruction."""


def resolve_cli_bin() -> str:
    """Resolve `dfs-cli` to a forward-slash path usable from Git's POSIX shell."""
    found = shutil.which("dfs-cli")
    if found:
        return pathlib.Path(found).resolve().as_posix()
    argv0 = pathlib.Path(sys.argv[0])
    if argv0.name.lower().startswith("dfs-cli") and argv0.is_file():
        return argv0.resolve().as_posix()
    return "dfs-cli"


def _hook_dir_posix(root: pathlib.Path, gdir: pathlib.Path) -> str:
    try:
        return f"{(gdir / HOOK_DIR_NAME).relative_to(root).as_posix()}"
    except ValueError:
        return (gdir / HOOK_DIR_NAME).as_posix()


def _is_dfs_scaffold(path: pathlib.Path) -> bool:
    """True for a hook this tool injected earlier: chaining it would re-run dead logic."""
    try:
        head = path.read_bytes()[:400].decode("utf-8", errors="replace")
    except OSError:
        return False
    return any(marker in head for marker in DFS_SCAFFOLD_MARKERS)


def _detect_upstream(root: pathlib.Path, gdir: pathlib.Path) -> str | None:
    """Find the repo's own pre-commit worth chaining to (never ours, never a dead scaffold)."""
    ours = (gdir / HOOK_DIR_NAME).resolve()
    candidates: list[pathlib.Path] = []
    configured = gitops.hooks_path(root)
    if configured:
        path = pathlib.Path(configured)
        candidates.append(path if path.is_absolute() else root / path)
    candidates.extend(root / rel for rel in UPSTREAM_CANDIDATES)
    candidates.append(gdir / "hooks")
    for directory in candidates:
        try:
            if directory.resolve() == ours:
                continue
        except OSError:
            pass
        for name in ("pre-commit", "pre-commit.adopted"):
            hook = directory / name
            if hook.is_file() and not _is_dfs_scaffold(hook):
                return hook.resolve().as_posix()
    return None


def _mirror_extra_hooks(root: pathlib.Path, gdir: pathlib.Path, *, dry_run: bool) -> list[str]:
    """Drop a forwarder for each of the repo's own hooks that is not pre-commit."""
    source = root / ".githooks"
    if not source.is_dir():
        return []
    notes: list[str] = []
    for name in FORWARDED_HOOKS:
        hook = source / name
        if not hook.is_file() or _is_dfs_scaffold(hook):
            continue
        if dry_run:
            notes.append(f"would forward .githooks/{name}")
            continue
        body = '#!/usr/bin/env sh\n# dfs overlay forwarder\nexec "' + hook.resolve().as_posix() + '" "$@"\n'
        write_bytes(gdir / HOOK_DIR_NAME / name, body.encode("utf-8"))
        try:
            os.chmod(gdir / HOOK_DIR_NAME / name, 0o755)
        except OSError:
            pass
        notes.append(f"forwarding .githooks/{name}")
    return notes


def _ensure_lines(path: pathlib.Path, wanted: tuple[str, ...], header: str, *, dry_run: bool, noun: str) -> str | None:
    existing = path.read_text(encoding="utf-8", errors="replace").splitlines() if path.exists() else []
    missing = [line for line in wanted if line not in existing]
    if not missing:
        return f"{path.name} already carries all {len(wanted)} {noun}(s)"
    prefix = "" if not existing else "\n"
    body = f"{prefix}{header}\n" + "\n".join(missing) + "\n"
    if dry_run:
        return f"would append {len(missing)} {noun}(s) to {path.name}"
    append_text(path, body)
    return f"added {len(missing)} {noun}(s) to {path.name}"


def _render_hook(template: bytes, upstream: str | None) -> bytes:
    text = template.decode("utf-8").replace("\r\n", "\n")
    return text.replace("__DFS_CLI_BIN__", resolve_cli_bin()).replace("__UPSTREAM_HOOK__", upstream or "").encode("utf-8")


def _update_stop_commands(entries: list[object]) -> bool:
    wired = False
    migrated = False
    for entry in entries:
        if not isinstance(entry, dict) or not isinstance(entry.get("hooks"), list):
            continue
        for hook in entry["hooks"]:
            if not isinstance(hook, dict) or hook.get("type") != "command":
                continue
            if hook.get("command") == LEGACY_STOP_HOOK_COMMAND:
                hook["command"] = STOP_HOOK_COMMAND
                migrated = True
            if hook.get("command") == STOP_HOOK_COMMAND:
                wired = True
    if not wired:
        entries.append({"matcher": "", "hooks": [{"type": "command", "command": STOP_HOOK_COMMAND}]})
    return migrated or not wired


def install_stop_hook(root: pathlib.Path, agent: str, *, dry_run: bool) -> list[str]:
    """Write the agent's Stop-hook config (currently: Claude Code settings.json)."""
    notes: list[str] = []
    if agent == "none":
        return notes
    target = root / ".claude" / "settings.json"
    payload: dict[str, object] = {}
    if target.is_file():
        try:
            loaded = json.loads(target.read_text(encoding="utf-8", errors="replace") or "{}")
        except json.JSONDecodeError as exc:
            raise InstallError(f"{target.as_posix()} is not valid JSON: {exc}") from exc
        if not isinstance(loaded, dict):
            raise InstallError(f"{target.as_posix()} must contain a JSON object")
        payload = loaded

    hooks = payload.setdefault("hooks", {})
    if not isinstance(hooks, dict):
        raise InstallError(f"{target.as_posix()}: 'hooks' must be an object")
    stop_entries = hooks.setdefault("Stop", [])
    if not isinstance(stop_entries, list):
        raise InstallError(f"{target.as_posix()}: 'hooks.Stop' must be an array")

    changed = _update_stop_commands(stop_entries)
    if not changed:
        return [f"{target.as_posix()}: Stop hook already wired"]
    body = json.dumps(payload, indent=2, ensure_ascii=False) + "\n"
    if dry_run:
        notes.append(f"would write Stop hook into {target.as_posix()}")
        return notes
    atomic_replace(target, body.encode("utf-8"))
    notes.append(f"wrote Stop hook into {target.as_posix()}")
    return notes


def _pi_extension_body() -> bytes:
    return pkg_resources.files("dfs_cli.data.hooks").joinpath("pi-stop.ts").read_bytes()


def _pi_extension_target(root: pathlib.Path) -> pathlib.Path:
    target = root / PI_EXTENSION
    for path in (target.parent.parent, target.parent, target):
        if path.is_symlink() or path.resolve() != path.absolute():
            raise InstallError(f"{path.as_posix()}: refusing to follow a Pi extension link")
    if target.exists() and (
        not target.is_file() or not target.read_bytes().startswith(_PI_MANAGED_HEADER + b"\n")
    ):
        raise InstallError(f"{target.as_posix()}: existing unmanaged Pi extension; will not overwrite it")
    return target


def _install_pi_extension(root: pathlib.Path, target: pathlib.Path, *, dry_run: bool) -> None:
    git_path = gitops.run_git(root, "rev-parse", "--git-path", "info/exclude")
    if git_path.returncode or not git_path.stdout.strip():
        raise InstallError(f"{root.as_posix()}: cannot resolve Git's local exclude file")
    excludes = pathlib.Path(git_path.stdout.strip())
    if not excludes.is_absolute():
        excludes = root / excludes
    note = _ensure_lines(
        excludes, ("/" + PI_EXTENSION,), "# Local DFS Pi adapter", dry_run=dry_run, noun="private exclude"
    )
    print(f"[OK] {note}")
    body = _pi_extension_body()
    if target.is_file() and target.read_bytes() == body:
        print(f"[OK] {target.as_posix()}: Pi extension already wired")
    elif dry_run:
        print(f"[DRY] would write Pi extension into {target.as_posix()}")
    else:
        atomic_replace(target, body)
        print(f"[OK] wrote Pi extension into {target.as_posix()}")


def _write_overlay_hook(root: pathlib.Path, gdir: pathlib.Path, *, dry_run: bool) -> tuple[str, str | None]:
    """Write `<git-dir>/dfs-hooks/pre-commit`; returns (hooksPath value, upstream hook)."""
    upstream = _detect_upstream(root, gdir)
    hook_path = gdir / HOOK_DIR_NAME / "pre-commit"
    if dry_run:
        print(f"[DRY] would write {hook_path.as_posix()} (upstream={upstream or 'none'})")
        return _hook_dir_posix(root, gdir), upstream

    template = pkg_resources.files("dfs_cli.data.hooks").joinpath(HOOK_TEMPLATE).read_bytes()
    write_bytes(hook_path, _render_hook(template, upstream))
    try:
        os.chmod(hook_path, 0o755)
    except OSError:
        pass
    print(f"[OK] installed {hook_path.as_posix()} (upstream={upstream or 'none'})")
    return _hook_dir_posix(root, gdir), upstream


def _apply_git_config(gdir: pathlib.Path, root: pathlib.Path, hooks_path: str, *, dry_run: bool) -> None:
    """Private-zone excludes, the LF pin, and the hooksPath switch."""
    for note in (
        _ensure_lines(
            gdir / "info" / "exclude",
            PRIVATE_EXCLUDES,
            "# Local private runtime state (never tracked)",
            dry_run=dry_run,
            noun="private exclude",
        ),
        _ensure_lines(
            gdir / "info" / "attributes",
            (ATTRIBUTES_PIN,),
            "# Deterministic LF line endings for hooks and shell scripts",
            dry_run=dry_run,
            noun="LF pin",
        ),
    ):
        print(f"[OK] {note}")

    current = gitops.hooks_path(root)
    if current == hooks_path:
        print(f"[OK] core.hooksPath already {hooks_path}")
    elif dry_run:
        print(f"[DRY] would set core.hooksPath: {current or '(unset)'} -> {hooks_path}")
    else:
        gitops.set_hooks_path(root, hooks_path, backup_key=HOOKS_PATH_BACKUP_KEY, previous=current)
        print(f"[OK] core.hooksPath: {current or '(unset)'} -> {hooks_path}")


def install(root: pathlib.Path, *, agent: str = "none", dry_run: bool = False, print_only: bool = False) -> int:
    """Mount the overlay pre-commit hook and optionally the agent Stop hook."""
    if print_only:
        print(_pi_extension_body().decode("utf-8") if agent == "pi" else STOP_HOOK_SNIPPET, end="")
        return 0

    repo_root = gitops.toplevel(root)
    if repo_root is None:
        raise InstallError(f"{root} is not a Git repository")
    if agent == "pi":
        root = repo_root
    gdir = gitops.git_dir(root)
    if gdir is None:
        raise InstallError(f"cannot resolve the Git directory for {root}")

    target = _pi_extension_target(root) if agent == "pi" else None
    hooks_path, _upstream = _write_overlay_hook(root, gdir, dry_run=dry_run)
    for note in _mirror_extra_hooks(root, gdir, dry_run=dry_run):
        print(f"[OK] {note}")
    _apply_git_config(gdir, root, hooks_path, dry_run=dry_run)

    if target is not None:
        _install_pi_extension(root, target, dry_run=dry_run)
    elif agent == "claude":
        for note in install_stop_hook(root, agent, dry_run=dry_run):
            print(f"[OK] {note}")
    if agent == "none":
        print("[NOTE] Agent Stop hook (add to .claude/settings.json, or re-run with --agent claude):")
        print(STOP_HOOK_SNIPPET, end="")
    return 0
