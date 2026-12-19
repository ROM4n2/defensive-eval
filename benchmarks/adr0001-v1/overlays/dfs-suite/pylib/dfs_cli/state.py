"""Per-worktree runtime receipt at `<git-dir>/dfs-state.json`.

Living inside the Git directory (not the worktree) means:
* nothing to `.gitignore`, no working-tree pollution;
* every `git worktree` gets its own receipt, so parallel worktrees never overwrite
  each other's verification state.
"""
from __future__ import annotations

import hashlib
import json
import pathlib
from dataclasses import asdict, dataclass, replace

from .common import gitops
from .common.fsio import atomic_replace

STATE_NAME = "dfs-state.json"
# The receipt *format* version, deliberately independent of the package version: removing
# CLI commands does not change the shape of this file, and `load_state` ignores the field,
# so bumping it on a feature release would only create phantom incompatibility.
SCHEMA_VERSION = "1"


@dataclass(frozen=True)
class State:
    """Last verification receipt plus the bounded-retry counter."""

    tree_hash: str = ""
    target: str = ""
    verified_at: str = ""
    fail_count: int = 0
    acceptance_key: str = ""

    @property
    def verified(self) -> bool:
        return bool(self.tree_hash)


def acceptance_key(tree_hash: str, command: list[str] | tuple[str, ...]) -> str:
    """Bind a local acceptance proof to both the tree and the effective argv."""
    payload = json.dumps([tree_hash, list(command)], separators=(",", ":"))
    return hashlib.sha256(payload.encode("utf-8")).hexdigest()


def state_path(root: pathlib.Path) -> pathlib.Path | None:
    """Resolve `<git-dir>/dfs-state.json`, or None outside a Git repository."""
    gdir = gitops.git_dir(root)
    return (gdir / STATE_NAME) if gdir is not None else None


def load_state(root: pathlib.Path) -> State:
    """Read the receipt; a missing or corrupt file reads as "never verified"."""
    path = state_path(root)
    if path is None or not path.is_file():
        return State()
    try:
        raw = json.loads(path.read_text(encoding="utf-8", errors="replace"))
    except (OSError, json.JSONDecodeError):
        return State()
    if not isinstance(raw, dict):
        return State()
    fail_count = raw.get("fail_count")
    return State(
        tree_hash=str(raw.get("tree_hash") or ""),
        target=str(raw.get("target") or ""),
        verified_at=str(raw.get("verified_at") or ""),
        acceptance_key=str(raw.get("acceptance_key") or ""),
        fail_count=int(fail_count) if isinstance(fail_count, int) and fail_count >= 0 else 0,
    )


def save_state(root: pathlib.Path, state: State) -> bool:
    """Atomically persist the receipt (UTF-8, LF, no BOM)."""
    path = state_path(root)
    if path is None:
        return False
    payload = {"schema_version": SCHEMA_VERSION, **asdict(state)}
    body = json.dumps(payload, indent=2, ensure_ascii=False) + "\n"
    atomic_replace(path, body.encode("utf-8"))
    return True


def record_pass(
    root: pathlib.Path, tree_hash: str, target: str, verified_at: str, *, accepted: str = ""
) -> State:
    """Store a passing receipt and clear the consecutive-block counter."""
    key = accepted or load_state(root).acceptance_key
    state = State(tree_hash=tree_hash, target=target, verified_at=verified_at, acceptance_key=key)
    save_state(root, state)
    return state


def record_failure(root: pathlib.Path) -> State:
    """Increment the consecutive-block counter, preserving the last receipt."""
    current = load_state(root)
    state = replace(current, fail_count=current.fail_count + 1)
    save_state(root, state)
    return state
