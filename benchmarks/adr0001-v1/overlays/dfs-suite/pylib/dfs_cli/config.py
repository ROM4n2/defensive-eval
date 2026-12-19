"""Optional `.dfs.toml` configuration with zero-config defaults.

The config is deliberately tiny: it only carries the knobs an agent-facing gate needs
(test engine template, protected paths, diff budget, retry ceiling, extra leak rules).
Hygiene/structure debt baselines stay in their own tracked JSON files so that
``--emit-baseline`` can be reviewed as a normal diff.
"""
from __future__ import annotations

import pathlib
import tomllib
from dataclasses import dataclass, field

CONFIG_REL = pathlib.Path(".dfs.toml")

# Paths an agent must never touch on its own. A match blocks the Stop gate with an
# instruction to hand the change back to the user instead of "fixing" the guard.
DEFAULT_PROTECTED_PATHS: tuple[str, ...] = (
    ".github/workflows/**",
    ".dfs.toml",
    ".githooks/**",
    ".git/hooks/**",
)

# Newly introduced skip markers. These are the mechanical shape of "make the red test
# go away": deleting/skipping the check instead of fixing the code.
DEFAULT_SKIP_MARKERS: tuple[str, ...] = (
    "pytest.mark.skip",
    "pytest.mark.skipif",
    "@unittest.skip",
    "unittest.skip(",
    "t.Skip(",
    "t.SkipNow(",
    "it.skip(",
    "describe.skip(",
    "@Disabled",
)

DEFAULT_MAX_FILES = 30
DEFAULT_MAX_CHANGED_LINES = 900
DEFAULT_MAX_STOP_FAILURES = 3
DEFAULT_MAP_MAX_STALE_COMMITS = 20

class ConfigError(Exception):
    """Malformed `.dfs.toml`; surfaced as a one-line blocking instruction, never a silent skip."""


_ALLOWED_SECTION_KEYS: dict[str, frozenset[str]] = {
    "tests": frozenset({"command", "fast_command", "acceptance_command"}),
    "gate": frozenset({
        "protected_paths",
        "skip_markers",
        "max_files",
        "max_changed_lines",
        "max_stop_failures",
        "map_max_stale_commits",
    }),
    "leak": frozenset({"extra_patterns"}),
}


def _validate_schema(raw: dict[str, object]) -> None:
    unknown_sections = sorted(set(raw) - set(_ALLOWED_SECTION_KEYS))
    if unknown_sections:
        if "run" in unknown_sections:
            raise ConfigError("unknown section [run] in .dfs.toml (did you mean [tests]?)")
        allowed = ", ".join(sorted(_ALLOWED_SECTION_KEYS))
        raise ConfigError(
            f"unknown section(s) in .dfs.toml: {', '.join(unknown_sections)} (allowed: {allowed})"
        )
    for name, allowed_keys in _ALLOWED_SECTION_KEYS.items():
        section = raw.get(name)
        if section is None:
            continue
        if not isinstance(section, dict):
            raise ConfigError(f"[{name}] must be a table")
        unknown_keys = sorted(set(section) - allowed_keys)
        if unknown_keys:
            allowed = ", ".join(sorted(allowed_keys))
            raise ConfigError(
                f"unknown key(s) in [{name}]: {', '.join(unknown_keys)} (allowed: {allowed})"
            )


@dataclass(frozen=True)
class Config:
    """Effective configuration (file values layered over engine-detected defaults)."""

    root: pathlib.Path
    test_command: tuple[str, ...]
    fast_command: tuple[str, ...] | None
    protected_paths: tuple[str, ...]
    skip_markers: tuple[str, ...]
    max_files: int
    max_changed_lines: int
    max_stop_failures: int
    map_max_stale_commits: int
    leak_extra_patterns: tuple[str, ...] = field(default=())
    source: str = "defaults"
    acceptance_command: tuple[str, ...] | None = None

    @property
    def engine(self) -> str:
        """Coarse engine label used for empty-run heuristics."""
        return engine_for(self.test_command)


def engine_for(command: list[str] | tuple[str, ...]) -> str:
    if not command:
        return ""
    head = pathlib.PurePath(command[0]).name.lower().removesuffix(".exe")
    if head in ("npm", "yarn", "pnpm", "node"):
        return "node"
    if "pytest" in head or "py.test" in head:
        return "pytest"
    if head.startswith("python") and "pytest" in " ".join(command):
        return "pytest"
    return head


def _venv_pytest(root: pathlib.Path) -> tuple[str, ...] | None:
    """Prefer the project's own virtualenv pytest over whatever is on PATH.

    `dfs-cli` is often installed in its own tool environment, where the project's test
    dependencies do not exist; pointing at `.venv` keeps `dfs-cli run` working out of the box.
    """
    for rel in (".venv/Scripts/pytest.exe", ".venv/bin/pytest"):
        candidate = root / rel
        if candidate.is_file():
            return (candidate.as_posix(), "-q")
    return None


def _detect_test_command(root: pathlib.Path) -> tuple[str, ...]:
    """Pick a safe, array-form test command from repository shape alone."""
    if (root / "go.mod").is_file():
        return ("go", "test", "./...")
    if (root / "package.json").is_file():
        return ("npm", "test", "--silent")
    if any((root / name).exists() for name in ("pyproject.toml", "setup.py", "pytest.ini", "tox.ini")):
        return _venv_pytest(root) or ("pytest", "-q")
    if (root / "tests").is_dir() or (root / "test").is_dir():
        return _venv_pytest(root) or ("pytest", "-q")
    return _venv_pytest(root) or ("pytest", "-q")


def _as_str_list(value: object, key: str) -> tuple[str, ...] | None:
    if value is None:
        return None
    if not isinstance(value, list) or not all(isinstance(item, str) for item in value):
        raise ConfigError(f"{key} must be an array of strings")
    return tuple(value)


def _as_int(value: object, key: str, minimum: int) -> int | None:
    if value is None:
        return None
    if isinstance(value, bool) or not isinstance(value, int):
        raise ConfigError(f"{key} must be an integer")
    if value < minimum:
        raise ConfigError(f"{key} must be >= {minimum}")
    return value


def load_config(root: pathlib.Path) -> Config:
    """Load `.dfs.toml` from `root`; a malformed file raises ConfigError (fail closed)."""
    path = root / CONFIG_REL
    detected = _detect_test_command(root)
    if not path.is_file():
        return Config(
            root=root,
            test_command=detected,
            fast_command=None,
            protected_paths=DEFAULT_PROTECTED_PATHS,
            skip_markers=DEFAULT_SKIP_MARKERS,
            max_files=DEFAULT_MAX_FILES,
            max_changed_lines=DEFAULT_MAX_CHANGED_LINES,
            max_stop_failures=DEFAULT_MAX_STOP_FAILURES,
            map_max_stale_commits=DEFAULT_MAP_MAX_STALE_COMMITS,
            source="defaults",
        )

    try:
        raw = tomllib.loads(path.read_text(encoding="utf-8", errors="replace"))
    except (tomllib.TOMLDecodeError, OSError) as exc:
        raise ConfigError(f"{CONFIG_REL.as_posix()} is not valid TOML: {exc}") from exc

    _validate_schema(raw)
    tests = raw.get("tests") or {}
    gate = raw.get("gate") or {}
    leak = raw.get("leak") or {}

    command = _as_str_list(tests.get("command"), "tests.command") or detected
    if not command:
        raise ConfigError("tests.command must contain at least one element")
    fast = _as_str_list(tests.get("fast_command"), "tests.fast_command")
    acceptance = _as_str_list(tests.get("acceptance_command"), "tests.acceptance_command")
    if acceptance is not None and (not acceptance or not acceptance[0].strip()):
        raise ConfigError("tests.acceptance_command must contain an executable")

    protected = _as_str_list(gate.get("protected_paths"), "gate.protected_paths")
    markers = _as_str_list(gate.get("skip_markers"), "gate.skip_markers")
    extra = _as_str_list(leak.get("extra_patterns"), "leak.extra_patterns")

    return Config(
        root=root,
        test_command=tuple(command),
        fast_command=tuple(fast) if fast else None,
        protected_paths=tuple(protected) if protected is not None else DEFAULT_PROTECTED_PATHS,
        skip_markers=tuple(markers) if markers is not None else DEFAULT_SKIP_MARKERS,
        max_files=_as_int(gate.get("max_files"), "gate.max_files", 1) or DEFAULT_MAX_FILES,
        max_changed_lines=_as_int(gate.get("max_changed_lines"), "gate.max_changed_lines", 1)
        or DEFAULT_MAX_CHANGED_LINES,
        max_stop_failures=_as_int(gate.get("max_stop_failures"), "gate.max_stop_failures", 1)
        or DEFAULT_MAX_STOP_FAILURES,
        map_max_stale_commits=_as_int(gate.get("map_max_stale_commits"), "gate.map_max_stale_commits", 0)
        if gate.get("map_max_stale_commits") is not None
        else DEFAULT_MAP_MAX_STALE_COMMITS,
        leak_extra_patterns=tuple(extra) if extra else (),
        source=CONFIG_REL.as_posix(),
        acceptance_command=acceptance,
    )


def glob_to_regex(pattern: str) -> str:
    """Translate a `**`-aware glob into an anchored regex body."""
    out: list[str] = []
    i = 0
    while i < len(pattern):
        char = pattern[i]
        if char == "*":
            if pattern.startswith("**", i):
                i += 2
                if i < len(pattern) and pattern[i] == "/":
                    i += 1
                    out.append("(?:.*/)?")
                else:
                    out.append(".*")
                continue
            out.append("[^/]*")
            i += 1
            continue
        if char == "?":
            out.append("[^/]")
            i += 1
            continue
        out.append(_re_escape(char))
        i += 1
    return "".join(out)


def _re_escape(char: str) -> str:
    return "\\" + char if char in r".^$+{}[]|()\\" else char
