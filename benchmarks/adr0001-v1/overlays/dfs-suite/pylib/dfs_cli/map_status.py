"""Repo-map staleness check (`.dfs/repo-map.md` frontmatter vs `HEAD`).

Disabled by construction when a repository never opted into a repo map: the `ci` gate
only calls this when the file exists.
"""
from __future__ import annotations

import pathlib
import sys

from .common.gitops import head_sha, run_git, toplevel

REPO_MAP_REL = pathlib.Path(".dfs") / "repo-map.md"


def _extract_generated_sha(text: str) -> str | None:
    from .common.frontmatter import parse_frontmatter

    return parse_frontmatter(text).get("generated_at_sha") or None


def run(target: pathlib.Path, *, max_stale_commits: int = 20) -> int:
    """Return 0 when the repo map is fresh enough, else 1 with a one-line fix instruction."""
    root = toplevel(target.resolve())
    if root is None:
        print(f"[BLOCK] map-status: not a git repository: {target}", file=sys.stderr)
        print("[NEXT] run this from a Git working tree, or drop the repo-map check.", file=sys.stderr)
        return 1

    map_path = root / REPO_MAP_REL
    if not map_path.is_file():
        print(f"[BLOCK] map-status: {REPO_MAP_REL.as_posix()} does not exist.", file=sys.stderr)
        print("[NEXT] regenerate the repo map (dfs-repo) or remove the map from CI.", file=sys.stderr)
        return 1

    try:
        text = map_path.read_text(encoding="utf-8")
    except OSError as exc:
        print(f"[BLOCK] map-status: cannot read {map_path}: {exc}", file=sys.stderr)
        print("[NEXT] fix the file permissions and re-run `dfs-cli check --mode ci`.", file=sys.stderr)
        return 1

    gen_sha = _extract_generated_sha(text)
    if not gen_sha:
        print(f"[BLOCK] map-status: {REPO_MAP_REL.as_posix()} lacks 'generated_at_sha' frontmatter.", file=sys.stderr)
        print("[NEXT] regenerate the repo map so its frontmatter carries the commit sha.", file=sys.stderr)
        return 1

    cur_head = head_sha(root)
    if not cur_head:
        print("[BLOCK] map-status: repository has no commits (HEAD unresolvable).", file=sys.stderr)
        print("[NEXT] commit at least once, then regenerate the repo map.", file=sys.stderr)
        return 1

    if run_git(root, "cat-file", "-e", f"{gen_sha}^{{commit}}").returncode != 0:
        print(f"[BLOCK] map-status: generated_at_sha '{gen_sha}' is not a commit in this repository.", file=sys.stderr)
        print("[NEXT] regenerate the repo map on this branch.", file=sys.stderr)
        return 1

    proc = run_git(root, "rev-list", "--count", f"{gen_sha}..HEAD")
    if proc.returncode != 0:
        print(f"[BLOCK] map-status: git rev-list failed: {proc.stderr.strip()}", file=sys.stderr)
        print("[NEXT] verify the repository is not shallow/partial, then re-run the gate.", file=sys.stderr)
        return 1

    dist = int(proc.stdout.strip() or "0")
    if dist > max_stale_commits:
        print(
            f"[BLOCK] map-status: {REPO_MAP_REL.as_posix()} is {dist} commit(s) behind HEAD "
            f"(limit={max_stale_commits}, generated_at_sha={gen_sha[:10]}, head={cur_head[:10]}).",
            file=sys.stderr,
        )
        print("[NEXT] regenerate .dfs/repo-map.md so it reflects current HEAD.", file=sys.stderr)
        return 1

    print(
        f"[PASS] map-status: {REPO_MAP_REL.as_posix()} is {dist} commit(s) behind HEAD "
        f"(limit={max_stale_commits}, generated_at_sha={gen_sha[:10]})."
    )
    return 0
