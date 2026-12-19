"""Session handoff rotation and verification (`dfs-cli handoff rotate|verify`).

Deliberately decoupled from any execution state machine: the handoff header carries only
``head_sha`` and ``branch``, both of which are facts Git already knows. There is nothing
here to reconcile with a ledger, because there is no ledger.
"""
from __future__ import annotations

import argparse
import json
import pathlib
import sys

from ..common.frontmatter import parse_frontmatter
from ..common.fsio import atomic_replace
from ..common.gitops import (
    branch_label,
    branch_labels_match,
    current_branch,
    head_sha,
    is_ignored,
    is_tracked,
    toplevel,
)

HANDOFF_REL = pathlib.Path(".dfs") / "handoff.md"
HANDOFF_PREV_REL = pathlib.Path(".dfs") / "handoff.prev.md"


def _resolve_root(args: argparse.Namespace) -> pathlib.Path | None:
    raw = args.target if getattr(args, "target", None) not in (None, ".") else (
        getattr(args, "global_cwd", None) or "."
    )
    target = pathlib.Path(raw).resolve()
    if not target.is_dir():
        return None
    return toplevel(target)


def cmd_handoff_rotate(args: argparse.Namespace) -> int:
    """Rotate `.dfs/handoff.md` -> `.dfs/handoff.prev.md` and scaffold a fresh header."""
    root = _resolve_root(args)
    if root is None:
        print("[BLOCK] handoff rotate: requires a valid git repository.", file=sys.stderr)
        print("[NEXT] run it from the repository root (or pass --target).", file=sys.stderr)
        return 1

    sha = head_sha(root) or "none"
    branch = current_branch(root) or "detached"

    handoff_path = root / HANDOFF_REL
    prev_path = root / HANDOFF_PREV_REL
    handoff_path.parent.mkdir(parents=True, exist_ok=True)

    rotated = False
    if handoff_path.is_file():
        atomic_replace(prev_path, handoff_path.read_bytes())
        handoff_path.unlink()
        rotated = True

    # Scaffold a fresh live handoff with the canonical header so verify has ground truth.
    header = f"---\nhead_sha: {sha}\nbranch: {branch}\n---\n"
    atomic_replace(handoff_path, header.encode("utf-8"))

    payload = {
        "head_sha": sha,
        "branch": branch,
        "rotated": rotated,
        "handoff_path": HANDOFF_REL.as_posix(),
        "prev_path": HANDOFF_PREV_REL.as_posix() if rotated else None,
    }
    if getattr(args, "json", False):
        print(json.dumps(payload, indent=2))
    else:
        print(f"head_sha: {sha}")
        print(f"branch: {branch}")
        print(f"rotated: {str(rotated).lower()}")
    return 0


def cmd_handoff_verify(args: argparse.Namespace) -> int:
    """Verify the handoff file exists, stays untracked, and matches live HEAD/branch."""
    root = _resolve_root(args)
    if root is None:
        print("[BLOCK] handoff verify: requires a valid git repository.", file=sys.stderr)
        print("[NEXT] run it from the repository root (or pass --target).", file=sys.stderr)
        return 1

    handoff_rel_posix = HANDOFF_REL.as_posix()
    handoff_path = root / HANDOFF_REL
    if not handoff_path.is_file():
        print(f"[BLOCK] handoff verify: missing {handoff_rel_posix}.", file=sys.stderr)
        print("[NEXT] run `dfs-cli handoff rotate` to scaffold it.", file=sys.stderr)
        return 1

    issues: list[str] = []
    if is_tracked(root, handoff_rel_posix):
        issues.append(f"{handoff_rel_posix} is tracked by git (must stay in the Private Zone)")
    if not is_ignored(root, handoff_rel_posix):
        issues.append(f"{handoff_rel_posix} is not ignored by git (add .dfs/ to .git/info/exclude)")

    fm = parse_frontmatter(handoff_path.read_text(encoding="utf-8", errors="replace"))
    expected_sha = (head_sha(root) or "none").strip().lower()
    live_branch = branch_label(root)

    actual_sha = (fm.get("head_sha") or "").strip().lower()
    actual_branch = (fm.get("branch") or "").strip()
    if not actual_sha:
        issues.append("missing 'head_sha' in frontmatter")
    elif expected_sha != "none" and not expected_sha.startswith(actual_sha) and actual_sha != expected_sha:
        issues.append(f"head_sha mismatch: handoff={actual_sha} live={expected_sha}")
    if not actual_branch:
        issues.append("missing 'branch' in frontmatter")
    elif not branch_labels_match(actual_branch, live_branch):
        issues.append(f"branch mismatch: handoff={actual_branch} live={live_branch}")

    if issues:
        print(f"[BLOCK] handoff verify: {len(issues)} issue(s):", file=sys.stderr)
        for item in issues:
            print(f"  - {item}", file=sys.stderr)
        print("[NEXT] run `dfs-cli handoff rotate` and re-author the live handoff.", file=sys.stderr)
        return 1

    print(
        f"[PASS] handoff verify: {handoff_rel_posix} "
        f"(head_sha={actual_sha[:10]}, branch={actual_branch}, ignored=true)."
    )
    return 0
