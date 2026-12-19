"""Leak detection patterns, binary magic headers, fixture exemptions, and allowlist loading."""
from __future__ import annotations

import fnmatch
import pathlib
import re

DEFAULT_ALLOWLIST_REL = pathlib.Path(".dfs") / "leak-allowlist"

INLINE_PRAGMAS = (
    "dfs-leak-ignore",
    "git:allow-secret",
    "git:allow-abs-path",
)

DEFAULT_FIXTURE_DIRS = ("tests/fixtures/", "testdata/")

PRIVATE_PATH_PREFIXES = (
    ".dfs/",
    ".worktrees/",
    "WORKMEMORY/",  # dfs-leak-ignore
)

PRIVATE_EXACT_NAMES = frozenset({
    ".dfs",
    ".worktrees",
    ".vault-exec-ledger.json",  # dfs-leak-ignore
})

SENSITIVE_NAME_PATTERNS = (
    ".env",
    "*.env",
    "*.secret",
    "*credentials*",
    "*.pem",
    "*.key",
    "*id_rsa*",
    "*id_ed25519*",
    "*.jks",
    "*.jks.b64",
    "*.keystore",
    "*.p12",
    "*.pfx",
    "*signing.properties",
    "*keystore.properties",
)

EXAMPLE_SUFFIXES = (".example", ".sample", ".template")

MAGIC_CANDIDATE_SUFFIXES = (
    ".jks", ".b64", ".keystore", ".p12", ".pfx", ".der",
    ".cer", ".p8", ".dat", ".bin", ".key", ".pem",
)

SECRET_PATTERNS: tuple[tuple[str, re.Pattern[str]], ...] = (
    ("OpenAI/Anthropic key", re.compile(r"sk-[A-Za-z0-9]{20,}")),
    ("AWS Access Key ID", re.compile(r"AKIA[A-Z0-9]{16}")),
    ("GitHub PAT (classic)", re.compile(r"ghp_[A-Za-z0-9]{36}")),
    ("GitHub PAT (fine-grained)", re.compile(r"github_pat_[A-Za-z0-9_]{20,}")),
    ("Google API Key", re.compile(r"AIza[A-Za-z0-9_-]{30,}")),
    ("Slack token", re.compile(r"xox[baprs]-[A-Za-z0-9-]{10,}")),
    ("JWT", re.compile(r"eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}")),
    ("PEM private key", re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----")),
)

PKM_KEYWORD_RE = re.compile(
    r"\b(?:coding-vault-search|search_vault|save_inbox_draft|find_similar_drafts|"  # dfs-leak-ignore
    r"promote_inbox_draft|99-Inbox|WORKMEMORY)\b|\.vault-exec-ledger\.json"  # dfs-leak-ignore
)

HOST_PATH_RE = re.compile(
    r"(?:"
    r"(?<![A-Za-z0-9_])[A-Za-z]:(?:/|\\{1,2})(?:Users|Code|WorkSpace|Obsidian|Desktop|Documents"
    r"|Downloads|AppData|ProgramData|Program Files|Java|Android)(?:/|\\{1,2}|$)"
    r"|"
    r"""(?:^|[\s"'`(])(?:/Users/[A-Za-z0-9._-]+/|/home/[A-Za-z0-9._-]+/|/[cde]/(?:Users|Code|WorkSpace)/)"""
    r"|"
    r"file:///(?:[A-Za-z]:|Users/|home/)"
    r")"
)

PLACEHOLDER_EXEMPT_RE = re.compile(r"<user>|\$HOME|\$\{HOME\}")


def _strip_dot_slash(rel: str) -> str:
    norm = rel.replace("\\", "/")
    while norm.startswith("./"):
        norm = norm[2:]
    return norm


class Allowlist:
    """Repository-local allowlist loaded from `.dfs/leak-allowlist`."""

    def __init__(self, path_globs: list[str], line_regexes: list[re.Pattern[str]]) -> None:
        self.path_globs = path_globs
        self.line_regexes = line_regexes

    def path_exempt(self, rel: str) -> bool:
        norm = _strip_dot_slash(rel)
        for prefix in DEFAULT_FIXTURE_DIRS:
            if norm.startswith(prefix) or f"/{prefix}" in norm:
                return True
        for pat in self.path_globs:
            if fnmatch.fnmatch(norm, pat) or norm == pat or (pat.endswith("/") and norm.startswith(pat)):
                return True
        return False

    def line_exempt(self, line: str) -> bool:
        if any(pragma in line for pragma in INLINE_PRAGMAS):
            return True
        for rx in self.line_regexes:
            if rx.search(line):
                return True
        return False


def compile_extra_patterns(specs: tuple[str, ...]) -> tuple[re.Pattern[str], ...]:
    """Compile `.dfs.toml` `[leak] extra_patterns`; a bad regex is a hard error."""
    compiled: list[re.Pattern[str]] = []
    for spec in specs:
        try:
            compiled.append(re.compile(spec))
        except re.error as exc:
            raise ValueError(f"invalid leak regex '{spec}': {exc}") from exc
    return tuple(compiled)


def load_allowlist(root: pathlib.Path, explicit: str | None = None) -> tuple[Allowlist | None, str | None]:
    """Load allowlist patterns. Returns `(Allowlist, None)` or `(None, error_msg)`."""
    path = pathlib.Path(explicit) if explicit else (root / DEFAULT_ALLOWLIST_REL)
    if not path.is_absolute():
        path = root / path
    if not path.is_file():
        if explicit:
            return None, f"allowlist file not found: {path}"
        return Allowlist([], []), None

    path_globs: list[str] = []
    line_regexes: list[re.Pattern[str]] = []
    for idx, raw in enumerate(path.read_text(encoding="utf-8", errors="replace").splitlines(), 1):
        entry = raw.strip()
        if not entry or entry.startswith("#"):
            continue
        if entry.startswith("path:"):
            path_globs.append(entry[5:].strip())
            continue
        try:
            line_regexes.append(re.compile(entry))
        except re.error as exc:
            return None, f"invalid regex in {path}:{idx}: {exc}"
    return Allowlist(path_globs, line_regexes), None


def is_private_path(rel: str) -> bool:
    norm = _strip_dot_slash(rel)
    if norm in PRIVATE_EXACT_NAMES:
        return True
    return any(norm.startswith(prefix) for prefix in PRIVATE_PATH_PREFIXES)


def is_sensitive_filename(rel: str) -> bool:
    norm = _strip_dot_slash(rel)
    name = pathlib.PurePosixPath(norm).name
    if any(name.endswith(s) for s in EXAMPLE_SUFFIXES):
        return False
    return any(fnmatch.fnmatch(name, pat) or fnmatch.fnmatch(norm, pat) for pat in SENSITIVE_NAME_PATTERNS)


def detect_magic_header(rel: str, header: bytes) -> str | None:
    norm = rel.replace("\\", "/").lower()
    if not any(norm.endswith(sfx) for sfx in MAGIC_CANDIDATE_SUFFIXES):
        return None
    if header.startswith(b"\xfe\xed\xfe\xed"):
        return "Java KeyStore (magic 0xFEEDFEED)"
    if header.startswith(b"\xce\xce\xce\xce"):
        return "Java KeyStore (magic 0xCECECECE)"
    if len(header) >= 2 and header[0] == 0x30 and header[1] in (0x80, 0x81, 0x82):
        return "DER / PKCS#12 container"
    if header.startswith(b"-----BEGIN ") and b"PRIVATE KEY" in header:
        return "PEM private key"
    return None


def scan_text_line(
    line: str, allowlist: Allowlist, extra_patterns: tuple[re.Pattern[str], ...] = ()
) -> tuple[str, str] | None:
    """Return `(tag, label)` if a text line leaks a secret, custom rule, PKM keyword, or local path."""
    if allowlist.line_exempt(line):
        return None
    for label, rx in SECRET_PATTERNS:
        if rx.search(line):
            return "LINE", label
    for rx in extra_patterns:
        match = rx.search(line)
        if match:
            return "CUSTOM", f"repository rule '{rx.pattern}' matched {match.group(0)!r}"
    m_pkm = PKM_KEYWORD_RE.search(line)
    if m_pkm:
        return "PKM", f"private vault/tooling reference '{m_pkm.group(0)}'"
    if HOST_PATH_RE.search(line) and not PLACEHOLDER_EXEMPT_RE.search(line):
        return "ABS_PATH", "hardcoded machine-local absolute path"
    return None
