"""Command router for the lightweight DFS gate: `run`, `check`, `handoff`, `install`.

Exit codes are binary: ``0`` allow, ``1`` block or error. Usage errors are converged too,
so a caller never has to distinguish "bad flag" from "gate blocked".
"""
from __future__ import annotations

import argparse
import pathlib
import sys

from . import __version__, check, install, runner
from .common.report import configure_stdio
from .config import ConfigError
from .handoff.commands import cmd_handoff_rotate, cmd_handoff_verify
from .install import InstallError


class UsageError(Exception):
    """Argparse-level failure, reported through the same two-line contract."""


class _Parser(argparse.ArgumentParser):
    """Argument parser that exits 1 (never argparse's default 2) on usage errors."""

    def error(self, message: str) -> None:  # type: ignore[override]
        raise UsageError(message)


def _root(args: argparse.Namespace) -> pathlib.Path:
    explicit = getattr(args, "target", None)
    if explicit not in (None, "."):
        return pathlib.Path(explicit).expanduser().resolve()
    return check.resolve_root(getattr(args, "global_cwd", None))


def _add_run_parser(sub: argparse._SubParsersAction[argparse.ArgumentParser]) -> None:
    p = sub.add_parser("run", help="Run the locked test engine and issue a tree-hash receipt")
    p.add_argument("target", nargs="?", help="Test file, directory, or package path (optional)")
    p.add_argument("--acceptance", action="store_true", help="Run the configured repository acceptance command")
    p.set_defaults(func=_cmd_run)


def _add_check_parser(sub: argparse._SubParsersAction[argparse.ArgumentParser]) -> None:
    p = sub.add_parser("check", help="Progressive gate: stop | pre-commit | ci")
    p.add_argument(
        "--mode",
        choices=(*check.MODES, "pre-push"),
        default="stop",
        help="stop (agent Stop hook, default), pre-commit (Git hook), ci (full audit)",
    )
    p.add_argument(
        "--only",
        choices=check.CI_STEPS,
        default=None,
        help="Run a single step (debugging): hygiene | structure | map-status | leak",
    )
    p.add_argument("--emit-baseline", action="store_true", help="Refresh the hygiene ratchet baseline")
    p.add_argument("--ratchet-guard", action="store_true", help="Fail if a baseline allowance rose vs HEAD")
    p.add_argument("--structure-base", default=None, metavar="REV",
                   help="Compare committed Python structure in HEAD against REV in CI")
    p.add_argument("--budget-s", type=int, default=180, help="Time budget for --mode pre-push")
    p.add_argument("--range", default=None, help="Explicit git rev range for --mode pre-push")
    p.add_argument("--claude-hook", action="store_true", help=argparse.SUPPRESS)
    p.add_argument("--require-acceptance", action="store_true", help="Require a matching local acceptance receipt")
    p.set_defaults(func=_cmd_check)


def _add_handoff_parser(sub: argparse._SubParsersAction[argparse.ArgumentParser]) -> None:
    p = sub.add_parser("handoff", help="Session handoff rotation and verification")
    hsub = p.add_subparsers(dest="handoff_action", required=True)

    p_rot = hsub.add_parser("rotate", help="Rotate .dfs/handoff.md -> .dfs/handoff.prev.md")
    p_rot.add_argument("--target", default=".", help="Target repository root")
    p_rot.add_argument("--json", action="store_true")
    p_rot.set_defaults(func=cmd_handoff_rotate)

    p_ver = hsub.add_parser("verify", help="Verify .dfs/handoff.md parity and Git exclusion")
    p_ver.add_argument("--target", default=".", help="Target repository root")
    p_ver.set_defaults(func=cmd_handoff_verify)


def _add_install_parser(sub: argparse._SubParsersAction[argparse.ArgumentParser]) -> None:
    p = sub.add_parser("install", help="Mount the overlay pre-commit hook and agent hook")
    p.add_argument("--target", default=".", help="Target repository root")
    p.add_argument("--agent", choices=("none", "claude", "pi"), default="none", help="Write a project-local agent completion check")
    p.add_argument("--dry-run", action="store_true", help="Preview changes without writing")
    p.add_argument("--print", dest="print_only", action="store_true", help="Print the selected agent adapter and exit")
    p.set_defaults(func=_cmd_install)


def build_parser() -> argparse.ArgumentParser:
    parser = _Parser(prog="dfs-cli", description="Lightweight progressive gate for AI coding agents")
    parser.add_argument("--version", action="version", version=f"dfs-cli {__version__}")
    parser.add_argument("-C", dest="global_cwd", default=None, help="Run as if started in this directory")
    sub = parser.add_subparsers(dest="command", required=True)

    _add_run_parser(sub)
    _add_check_parser(sub)
    _add_handoff_parser(sub)
    _add_install_parser(sub)
    return parser


def _cmd_run(args: argparse.Namespace) -> int:
    target = getattr(args, "target", None)
    if isinstance(target, str) and target.startswith("-"):
        print(f"[BLOCK] run: refusing option-like target {target!r}", file=sys.stderr)
        print("[NEXT] pass a plain path, e.g. `dfs-cli run tests/test_api.py`.", file=sys.stderr)
        return 1
    # `run`'s positional argument is a test path, so the root comes from -C / the Git toplevel.
    return runner.run(check.resolve_root(args.global_cwd), target or None, acceptance=args.acceptance)


def _cmd_check(args: argparse.Namespace) -> int:
    root = _root(args)
    if args.structure_base is not None and (
        not args.structure_base.strip() or args.mode != "ci" or args.only not in (None, "structure")
        or args.emit_baseline or args.require_acceptance or args.claude_hook
    ):
        raise UsageError("--structure-base requires --mode ci with the structure step and no --emit-baseline")
    if args.require_acceptance:
        if args.mode != "stop" or args.only or args.emit_baseline or args.ratchet_guard or args.claude_hook:
            raise UsageError("--require-acceptance is a standalone local receipt check")
        return check.require_acceptance(root)
    if args.claude_hook:
        if args.mode != "stop" or args.only or args.emit_baseline or args.ratchet_guard:
            raise UsageError("--claude-hook is only for the Stop hook")
        return check.run_claude_stop(root)
    if args.mode == "pre-push":
        return check.run_push(root, budget_s=args.budget_s, rev_range=args.range)
    return check.run(
        root,
        mode=args.mode,
        only=args.only,
        emit_baseline=args.emit_baseline,
        ratchet_guard=args.ratchet_guard,
        structure_base=args.structure_base,
    )


def _cmd_install(args: argparse.Namespace) -> int:
    try:
        return install.install(
            _root(args),
            agent=args.agent,
            dry_run=args.dry_run,
            print_only=args.print_only,
        )
    except InstallError as exc:
        print(f"[BLOCK] install: {exc}", file=sys.stderr)
        print("[NEXT] fix the repository state above, then re-run `dfs-cli install`.", file=sys.stderr)
        return 1


def main(argv: list[str] | None = None) -> int:
    configure_stdio()
    try:
        args = build_parser().parse_args(argv)
        return int(args.func(args))
    except UsageError as exc:
        print(f"[BLOCK] bad usage: {exc}", file=sys.stderr)
        print("[NEXT] run `dfs-cli --help`; commands are run / check / handoff / install.", file=sys.stderr)
        return 1
    except ConfigError as exc:
        print(f"[BLOCK] config: {exc}", file=sys.stderr)
        print("[NEXT] fix .dfs.toml and re-run the command.", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("[BLOCK] interrupted.", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
