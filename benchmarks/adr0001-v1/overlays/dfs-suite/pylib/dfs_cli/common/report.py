"""UTF-8 stdio safety and structured tag output."""
from __future__ import annotations

import sys


def configure_stdio() -> None:
    """Reconfigure stdout/stderr to UTF-8 with replacement to avoid Windows GBK crashes."""
    if sys.stdout and hasattr(sys.stdout, "reconfigure"):
        try:
            sys.stdout.reconfigure(encoding="utf-8", errors="replace")
        except Exception:
            pass
    if sys.stderr and hasattr(sys.stderr, "reconfigure"):
        try:
            sys.stderr.reconfigure(encoding="utf-8", errors="replace")
        except Exception:
            pass


def say(tag: str, message: str, *, err: bool = False) -> None:
    """Emit a tagged status line without crashing on restricted console encodings."""
    stream = sys.stderr if err else sys.stdout
    line = f"[{tag}] {message}"
    try:
        print(line, file=stream)
    except UnicodeEncodeError:
        print(line.encode("ascii", "replace").decode("ascii"), file=stream)
