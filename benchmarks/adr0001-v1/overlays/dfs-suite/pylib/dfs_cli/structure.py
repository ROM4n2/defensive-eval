"""Repository structure gate: coupling, cycles, and the signatures of generated bloat.

Complements ``hygiene.py`` (size / host paths / conflicts / AST-parse) with the *shape*
checks that catch a codebase turning into a pile:

- ``[CYCLE]``       import cycle among repo-internal modules
- ``[FANOUT]``      one module importing too many internal modules (hub / god module)
- ``[FUNC_LEN]``    function or method too long
- ``[NEST]``        nesting depth beyond the guard-clause ceiling
- ``[CLASS]``       class with too many methods (god object)
- ``[STUB]``        agent-generated placeholder: bare ``pass`` body, elision comments,
                    TODO/FIXME, or ``NotImplementedError`` outside an abstract context
- ``[VACUOUS_TEST]`` a ``test_*`` function whose body asserts nothing at all

The last two are the reason this gate exists alongside the hygiene gate. A bloat-oriented
code generator does not usually write one huge file; it writes many plausible-looking
functions whose bodies are stubs, and leaves elision markers where it ran out of context.
Those signatures pass a size check and a syntax check, and they are the actual leading
indicator of a codebase that will need rewriting.

Python only (``ast``). Other languages are counted, not analysed.

Baseline tolerance: ``data/repo_structure.json`` may set ``allowed_*`` counts to tolerate
existing findings per class, so a repo with historical debt can land the gate green today.
Suppressed counts are always printed in the verdict line.
"""
from __future__ import annotations

import ast
from collections import Counter
from dataclasses import dataclass
import json
import re
import subprocess
import sys
from pathlib import Path, PurePosixPath

from .common.git_snapshot import SnapshotError, read_snapshot, require_ancestor, resolve_commit

CONFIG_PATH = Path("data") / "repo_structure.json"

DEFAULTS: dict[str, int] = {
    "max_fanout": 12,          # internal modules imported by one module
    "max_function_lines": 60,  # one function/method body
    "max_nesting": 4,          # If/For/While/With/Try nesting inside one function
    "max_methods": 20,         # methods per class
    "max_cycle_length": 0,     # 0 = any cycle length is a violation
    # Opt-in checks (0 / -1 = disabled). OFF by default on purpose: bootstrap installs this
    # gate into repositories that already exist, and a gate that lands red on day one gets
    # deleted. Enable per repo once the baseline is clean.
    "max_dup_lines": 0,        # >0 enables [DUP]; duplicated block size that counts as a clone
    "require_test_for_src": 0, # 1 enables [TEST_GAP]; every src/ module needs a test file
    "max_dead_exports": -1,    # >=0 enables [DEAD]; tolerance for unreferenced public symbols
    # Baseline tolerance (ratchet): allow N existing findings of each class. 0 = enforce all.
    "allowed_cycle": 0,
    "allowed_fanout": 0,
    "allowed_func_len": 0,
    "allowed_nest": 0,
    "allowed_class": 0,
    "allowed_stub": 0,
    "allowed_vacuous_test": 0,
}

# Tag -> config key for the default-class ratchet.
RATCHET_KEYS: dict[str, str] = {
    "[CYCLE]": "allowed_cycle",
    "[FANOUT]": "allowed_fanout",
    "[FUNC_LEN]": "allowed_func_len",
    "[NEST]": "allowed_nest",
    "[CLASS]": "allowed_class",
    "[STUB]": "allowed_stub",
    "[VACUOUS_TEST]": "allowed_vacuous_test",
}

SKIP_DIRS = frozenset(
    {".git", ".venv", "venv", "node_modules", "__pycache__", ".mypy_cache", ".pytest_cache",
     "build", "dist", ".tox", ".eggs", "site-packages", ".worktrees"}
)

# Source roots scanned for [DEAD] / [TEST_GAP]. Order matters: the first match wins.
SOURCE_ROOTS = ("src", "lib", "app")

# Test roots searched for a module's corresponding test file.
TEST_ROOTS = ("tests", "test")

# Elision / placeholder markers: the fingerprint of context-truncated generation.
# Every alternative must be an *elision phrase*, not a bare word.
STUB_COMMENT_RE = re.compile(
    r"(?:#|//)\s*(?:"
    r"\.\.\.|…"
    r"|(?:the\s+)?rest\s+(?:of\s+(?:the\s+)?(?:code|implementation|body|file|method|function)\s+)?"
    r"(?:is\s+)?(?:unchanged|omitted|the\s+same)"
    r"|remaining\s+(?:code|implementation|methods?|functions?)\s+(?:unchanged|omitted)"
    r"|(?:code|implementation|body)\s+(?:unchanged|omitted|truncated)"
    r"|same\s+as\s+(?:above|before)"
    r"|implementation\s+here"
    r"|unchanged\s+from\s+(?:above|before|original)"
    r")",
    re.IGNORECASE,
)
TODO_RE = re.compile(r"(?:#|//)\s*(TODO|FIXME|XXX|HACK)\b", re.IGNORECASE)
# A `pass`-only or `...`-only body is a stub; `raise NotImplementedError` is a stub unless abstract.
ABSTRACT_BASES = frozenset({"ABC", "ABCMeta", "Protocol"})

# Names that are never "dead exports": entry points, and framework hooks called by name.
EXEMPT_EXPORT_NAMES = frozenset({
    "main", "setup", "teardown_module", "teardown_function",
    "pytest_sessionstart", "pytest_sessionfinish", "pytest_collection_modifyitems",
    "pytest_configure", "pytest_unconfigure", "pytest_addoption",
})
EXEMPT_EXPORT_PREFIXES = ("pytest_", "test_", "visit_")


class StructureError(Exception):
    """The gate could not run (bad config). Never reported as a violation."""


@dataclass(frozen=True)
class Finding:
    tag: str
    subject: tuple[str, ...]
    detail: str

    @property
    def key(self) -> tuple[str, ...]:
        return (self.tag, *self.subject)

    def __str__(self) -> str:
        return f"{self.tag} {self.detail}"


def _parse_config(text: str | None) -> dict[str, int]:
    cfg = dict(DEFAULTS)
    if text is None:
        return cfg
    try:
        loaded = json.loads(text)
    except json.JSONDecodeError as exc:
        raise StructureError(f"{CONFIG_PATH.as_posix()} is not valid JSON: {exc}") from exc
    if not isinstance(loaded, dict):
        raise StructureError(f"{CONFIG_PATH.as_posix()} must contain a JSON object")
    for key in DEFAULTS:
        val = loaded.get(key)
        if isinstance(val, (int, float)) and not isinstance(val, bool) and val >= 0:
            cfg[key] = int(val)
    return cfg


def load_config(root: Path) -> dict[str, int]:
    """Optional per-repo overrides. Malformed config raises, never a silent fallback."""
    path = root / CONFIG_PATH
    try:
        return _parse_config(path.read_text(encoding="utf-8") if path.is_file() else None)
    except (OSError, UnicodeError) as exc:
        raise StructureError(f"cannot read {CONFIG_PATH.as_posix()}: {exc}") from exc


def _is_python_path(path: PurePosixPath) -> bool:
    return path.name.endswith(".py") and not SKIP_DIRS.intersection(path.parts[:-1])


def iter_python_files(root: Path) -> list[Path]:
    return [
        path for path in sorted(root.rglob("*.py"))
        if _is_python_path(PurePosixPath(path.relative_to(root).as_posix()))
    ]


def _module_name(rel: str) -> str:
    parts = list(PurePosixPath(rel).with_suffix("").parts)
    if parts and parts[-1] == "__init__":
        parts = parts[:-1]
    return ".".join(parts)


def _scoped_nodes(node: ast.AST, scope: tuple[str, ...] = ()):
    """Yield named definitions with their lexical path rather than their line number."""
    if isinstance(node, (ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef)):
        scope = (*scope, node.name)
        yield node, scope
    for child in ast.iter_child_nodes(node):
        yield from _scoped_nodes(child, scope)


def _is_abstract_class(node: ast.ClassDef) -> bool:
    for base in node.bases:
        name = base.attr if isinstance(base, ast.Attribute) else getattr(base, "id", "")
        if name in ABSTRACT_BASES:
            return True
    return False


def _is_abstract_method(func: ast.AST) -> bool:
    for dec in getattr(func, "decorator_list", []):
        name = dec.attr if isinstance(dec, ast.Attribute) else getattr(dec, "id", "")
        if name in {"abstractmethod", "abstractproperty"}:
            return True
    return False


def _body_is_stub(func: ast.FunctionDef | ast.AsyncFunctionDef) -> str | None:
    """Return a reason string when the function body is a placeholder, else None."""
    # An abstract method is *supposed* to have no body; that is the contract, not a stub.
    if _is_abstract_method(func):
        return None
    body = [n for n in func.body if not isinstance(n, ast.Expr) or not isinstance(n.value, ast.Constant)
            or not isinstance(n.value.value, str)]
    # Drop a leading docstring from the "real body" view.
    if func.body and isinstance(func.body[0], ast.Expr) and isinstance(func.body[0].value, ast.Constant) \
            and isinstance(func.body[0].value.value, str):
        body = func.body[1:]
    if not body:
        return "empty body (docstring only)"
    if len(body) == 1:
        only = body[0]
        if isinstance(only, ast.Pass):
            return "body is only `pass`"
        if isinstance(only, ast.Expr) and isinstance(only.value, ast.Constant) and only.value.value is Ellipsis:
            return "body is only `...`"
        if isinstance(only, ast.Raise):
            exc = only.exc
            name = ""
            if isinstance(exc, ast.Call):
                name = exc.func.attr if isinstance(exc.func, ast.Attribute) else getattr(exc.func, "id", "")
            elif isinstance(exc, ast.Name):
                name = exc.id
            if name == "NotImplementedError" and not _is_abstract_method(func):
                return "raises NotImplementedError outside an abstract method"
    return None


def _nesting_depth(node: ast.AST, depth: int = 0) -> int:
    """Deepest control-flow nesting inside a function body."""
    nesting_types = (ast.If, ast.For, ast.AsyncFor, ast.While, ast.With, ast.AsyncWith, ast.Try,
                     ast.IfExp, ast.Match)
    worst = depth
    for child in ast.iter_child_nodes(node):
        if isinstance(child, (ast.FunctionDef, ast.AsyncFunctionDef, ast.Lambda)):
            continue  # a nested function is its own scope
        inner = depth + 1 if isinstance(child, nesting_types) else depth
        worst = max(worst, _nesting_depth(child, inner))
    return worst


def _span_lines(node: ast.AST) -> int:
    start = getattr(node, "lineno", 1)
    end = getattr(node, "end_lineno", start) or start
    return end - start + 1


def analyse_module(rel: str, tree: ast.Module, cfg: dict[str, int]) -> list[Finding]:
    """Shape checks for one parsed module."""
    findings: list[Finding] = []
    for node, scope in _scoped_nodes(tree):
        subject = (rel, *scope)
        location = f"{rel}:{node.lineno}: {'.'.join(scope)}"
        if isinstance(node, ast.ClassDef):
            methods = sum(isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef)) for n in node.body)
            if methods > cfg["max_methods"]:
                findings.append(Finding(
                    "[CLASS]", subject, f"{location} has {methods} methods (> {cfg['max_methods']}); split responsibilities",
                ))
            continue
        length = _span_lines(node)
        if length > cfg["max_function_lines"]:
            findings.append(Finding(
                "[FUNC_LEN]", subject, f"{location}() is {length} lines (> {cfg['max_function_lines']}); extract helpers",
            ))
        depth = _nesting_depth(node)
        if depth > cfg["max_nesting"]:
            findings.append(Finding(
                "[NEST]", subject, f"{location}() nests {depth} levels (> {cfg['max_nesting']}); use guard clauses",
            ))
        reason = _body_is_stub(node)
        if reason:
            tag = "[VACUOUS_TEST]" if node.name.startswith("test_") else "[STUB]"
            findings.append(Finding(tag, subject, f"{location}(): {reason}"))
    return findings


def _scan_text_markers(rel: str, text: str) -> list[Finding]:
    """Compare markers by full stripped line; preserve duplicates as separate findings."""
    findings: list[Finding] = []
    for lineno, line in enumerate(text.splitlines(), 1):
        if STUB_COMMENT_RE.search(line):
            label = "elision marker (context-truncated generation)"
        elif TODO_RE.search(line):
            label = "placeholder marker"
        else:
            continue
        marker = line.strip()
        findings.append(Finding("[STUB]", (rel, "", marker), f"{rel}:{lineno}: {label}: {marker[:70]}"))
    return findings


def _public_symbols(tree: ast.Module) -> list[tuple[str, int]]:
    """Top-level names a module exports: functions, classes, and module-level constants."""
    out: list[tuple[str, int]] = []
    for node in tree.body:
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
            name = node.name
            if name.startswith("_") or name in EXEMPT_EXPORT_NAMES:
                continue
            if any(name.startswith(p) for p in EXEMPT_EXPORT_PREFIXES):
                continue
            out.append((name, node.lineno))
        elif isinstance(node, ast.Assign) and len(node.targets) == 1:
            target = node.targets[0]
            if isinstance(target, ast.Name) and target.id.isupper() and not target.id.startswith("_"):
                out.append((target.id, node.lineno))
    return out


def check_dead_exports(sources: dict[str, str], trees: dict[str, ast.Module], rel_of: dict[str, str],
                       cfg: dict[str, int]) -> list[Finding]:
    """[DEAD] public symbols that nothing in the repo imports or references."""
    limit = cfg["max_dead_exports"]
    if limit < 0:
        return []
    corpus = "\n".join(
        text for rel, text in sources.items() if PurePosixPath(rel).parts[0] not in TEST_ROOTS
    )
    failures: list[Finding] = []
    for mod, tree in sorted(trees.items()):
        rel = rel_of[mod]
        if PurePosixPath(rel).parts[0] in TEST_ROOTS:
            continue
        for name, lineno in _public_symbols(tree):
            # Count occurrences: one is the definition itself. More than one means it is referenced.
            if corpus.count(name) > 1:
                continue
            failures.append(Finding("[DEAD]", (rel, name), f"{rel}:{lineno}: '{name}' is never referenced"))
    if len(failures) <= limit:
        return []
    return failures


def check_test_coverage_by_file(sources: dict[str, str], trees: dict[str, ast.Module], rel_of: dict[str, str],
                                cfg: dict[str, int]) -> list[Finding]:
    """[TEST_GAP] every module under a source root must have a corresponding test file."""
    if cfg["require_test_for_src"] <= 0:
        return []
    test_stems: set[str] = set()
    for rel in sources:
        p = PurePosixPath(rel)
        if p.parts[0] not in TEST_ROOTS:
            continue
        stem = p.stem
        test_stems.add(stem)
        # Both conventions are common: tests/test_widget.py and tests/widget_test.py
        if stem.startswith("test_"):
            test_stems.add(stem[len("test_"):])
        elif stem.endswith("_test"):
            test_stems.add(stem[: -len("_test")])
    failures: list[Finding] = []
    for mod in sorted(trees):
        rel = rel_of[mod]
        top = PurePosixPath(rel).parts[0]
        if top not in SOURCE_ROOTS:
            continue
        stem = PurePosixPath(rel).stem
        if stem == "__init__" or stem in test_stems:
            continue
        failures.append(Finding(
            "[TEST_GAP]", (rel,), f"{rel}: no test file (expected tests/test_{stem}.py or tests/{stem}_test.py)",
        ))
    return failures


def _normalized_shape(node: ast.AST) -> str:
    """A clone-detection key: signature and body, with identifiers and literals erased.

    The **name is erased but the arity is kept**: two functions with identical bodies and
    identical arity are the duplicate this check exists to find, while different signatures
    that merely share a body are not.
    """
    sig = ast.arguments(
        posonlyargs=[], args=list(node.args.args), vararg=node.args.vararg,
        kwonlyargs=list(node.args.kwonlyargs), kw_defaults=[], kwarg=node.args.kwarg,
        defaults=[],
    )
    body = ast.Module(body=list(node.body), type_ignores=[])

    class Erase(ast.NodeTransformer):
        def visit_Name(self, n: ast.Name) -> ast.AST:
            return ast.copy_location(ast.Name(id="_", ctx=n.ctx), n)

        def visit_Attribute(self, n: ast.Attribute) -> ast.AST:
            self.generic_visit(n)
            return ast.copy_location(ast.Attribute(value=n.value, attr="_", ctx=n.ctx), n)

        def visit_Constant(self, n: ast.Constant) -> ast.AST:
            return ast.copy_location(ast.Constant(value=None), n)

        def visit_arg(self, n: ast.arg) -> ast.AST:
            # Erase the parameter name but keep the annotation: `x: int` and `x: str` differ.
            self.generic_visit(n)
            return ast.copy_location(ast.arg(arg="_", annotation=n.annotation), n)

        def visit_FunctionDef(self, n: ast.FunctionDef) -> ast.AST:
            # Nested functions: erase their name too, keep their body.
            self.generic_visit(n)
            return ast.copy_location(ast.FunctionDef(
                name="_", args=n.args, body=n.body, decorator_list=[], returns=n.returns,
                type_comment=n.type_comment,
            ), n)

        visit_AsyncFunctionDef = visit_FunctionDef  # type: ignore[assignment]

    wrapper = ast.Module(
        body=[ast.FunctionDef(name="_", args=sig, body=body.body, decorator_list=[],
                              returns=None, type_comment=None)],
        type_ignores=[],
    )
    erased = ast.fix_missing_locations(Erase().visit(wrapper))
    return ast.dump(erased, annotate_fields=False, include_attributes=False)


def _function_shapes(tree: ast.Module, min_lines: int) -> dict[str, int]:
    """Map each qualifying function's normalised shape to its line number."""
    shapes: dict[str, int] = {}
    for node in ast.walk(tree):
        if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        if _span_lines(node) < min_lines:
            continue
        try:
            shapes[_normalized_shape(node)] = node.lineno
        except (SyntaxError, ValueError):
            continue
    return shapes


def _is_mirrored_copy(rel: str, other: str) -> bool:
    """True when one path is a suffix of the other — the same file reached via two roots."""
    a, b = rel.split("/"), other.split("/")
    return a[-min(len(a), len(b)):] == b[-min(len(a), len(b)):] and (len(a) != len(b))


def check_duplicates(trees: dict[str, ast.Module], rel_of: dict[str, str],
                     cfg: dict[str, int]) -> list[Finding]:
    """[DUP] the same function body appearing in more than one place."""
    min_lines = cfg["max_dup_lines"]
    if min_lines <= 0:
        return []
    seen: dict[str, tuple[str, int]] = {}
    failures: list[Finding] = []
    for mod in sorted(trees):
        rel = rel_of[mod]
        for shape, lineno in _function_shapes(trees[mod], min_lines).items():
            if shape not in seen:
                seen[shape] = (rel, lineno)
                continue
            first_rel, first_line = seen[shape]
            if _is_mirrored_copy(rel, first_rel):
                continue
            failures.append(Finding(
                "[DUP]", (rel, shape), f"{rel}:{lineno}: function body duplicates {first_rel}:{first_line}",
            ))
    return failures


def resolve_imports(mod: str, tree: ast.Module, known: set[str]) -> set[str]:
    """Internal module names this module imports."""
    targets: set[str] = set()

    def consider(candidate: str) -> None:
        if candidate and candidate != mod and candidate in known:
            targets.add(candidate)

    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                parts = alias.name.split(".")
                for i in range(1, len(parts) + 1):
                    consider(".".join(parts[:i]))
            continue
        if not isinstance(node, ast.ImportFrom):
            continue

        base = node.module or ""
        if node.level:
            pkg = mod.rsplit(".", 1)[0] if "." in mod else ""
            pkg_parts = pkg.split(".") if pkg else []
            up = node.level - 1
            if up and up <= len(pkg_parts):
                pkg_parts = pkg_parts[: len(pkg_parts) - up]
            base = ".".join([*pkg_parts, base]) if base else ".".join(pkg_parts)
        consider(base)
        for alias in node.names:
            if alias.name != "*":
                consider(f"{base}.{alias.name}" if base else alias.name)
    return targets


def find_cycles(graph: dict[str, set[str]]) -> list[list[str]]:
    """Tarjan-style SCC detection; every SCC of size > 1 is a cycle cluster."""
    index: dict[str, int] = {}
    low: dict[str, int] = {}
    on_stack: dict[str, bool] = {}
    stack: list[str] = []
    result: list[list[str]] = []
    counter = [0]

    def strongconnect(node: str) -> None:
        index[node] = low[node] = counter[0]
        counter[0] += 1
        stack.append(node)
        on_stack[node] = True
        for nxt in sorted(graph.get(node, ())):
            if nxt not in index:
                strongconnect(nxt)
                low[node] = min(low[node], low[nxt])
            elif on_stack.get(nxt):
                low[node] = min(low[node], index[nxt])
        if low[node] == index[node]:
            component: list[str] = []
            while True:
                w = stack.pop()
                on_stack[w] = False
                component.append(w)
                if w == node:
                    break
            if len(component) > 1:
                result.append(sorted(component))

    for node in sorted(graph):
        if node not in index:
            strongconnect(node)
    return sorted(result)


def apply_baseline_tolerance(
    failures: list[str], cfg: dict[str, int]
) -> tuple[list[str], dict[str, tuple[int, int]]]:
    """Absorb up to ``allowed_*`` findings per class; return the rest plus a suppression report."""
    seen: dict[str, int] = {}
    absorbed: dict[str, int] = {}
    kept: list[str] = []
    for msg in failures:
        tag = msg.split(" ", 1)[0]
        limit = cfg[RATCHET_KEYS[tag]] if tag in RATCHET_KEYS else 0
        seen[tag] = seen.get(tag, 0) + 1
        if limit and seen[tag] <= limit:
            absorbed[tag] = absorbed.get(tag, 0) + 1
            continue
        kept.append(msg)
    report = {tag: (absorbed[tag], seen[tag]) for tag in sorted(absorbed)}
    return kept, report


def _collect_findings(
    sources: dict[str, str], cfg: dict[str, int], *, cycle_edges: bool = False,
) -> tuple[list[Finding], int, list[str]]:
    trees: dict[str, ast.Module] = {}
    rel_of: dict[str, str] = {}
    findings: list[Finding] = []
    skipped: list[str] = []
    for rel, source in sorted(sources.items()):
        try:
            tree = ast.parse(source, filename=rel)
        except SyntaxError as exc:
            skipped.append(f"{rel}:{exc.lineno}")
            continue
        mod = _module_name(rel)
        trees[mod], rel_of[mod] = tree, rel
        findings.extend(analyse_module(rel, tree, cfg))
        findings.extend(_scan_text_markers(rel, source))

    known = set(trees)
    graph = {mod: resolve_imports(mod, tree, known) for mod, tree in trees.items()}
    findings.extend(_graph_findings(graph, rel_of, cfg, cycle_edges=cycle_edges))
    findings.extend(check_dead_exports(sources, trees, rel_of, cfg))
    findings.extend(check_test_coverage_by_file(sources, trees, rel_of, cfg))
    findings.extend(check_duplicates(trees, rel_of, cfg))
    return findings, len(trees), skipped


def _graph_findings(
    graph: dict[str, set[str]], rel_of: dict[str, str], cfg: dict[str, int], *, cycle_edges: bool,
) -> list[Finding]:
    findings: list[Finding] = []
    for mod, targets in graph.items():
        if len(targets) > cfg["max_fanout"]:
            rel = rel_of[mod]
            findings.append(Finding(
                "[FANOUT]", (rel,), f"{rel}: imports {len(targets)} internal modules "
                f"(> {cfg['max_fanout']}); split it or introduce a seam",
            ))
    for component in find_cycles(graph):
        if cfg["max_cycle_length"] and len(component) > cfg["max_cycle_length"]:
            continue
        if cycle_edges:
            members = set(component)
            for source in component:
                for target in sorted(graph[source] & members):
                    src, dst = rel_of[source], rel_of[target]
                    findings.append(Finding("[CYCLE]", (src, dst), f"{src} -> {dst} (cyclic import)"))
        else:
            paths = tuple(rel_of[mod] for mod in component)
            members_text = " <-> ".join(paths)
            findings.append(Finding("[CYCLE]", paths, f"import cycle among {len(paths)} modules: {members_text}"))
    return findings


def collect_failures(root: Path, cfg: dict[str, int]) -> tuple[list[str], int, list[str]]:
    """Run the existing working-tree audit, preserving count-based reports."""
    sources: dict[str, str] = {}
    unreadable: list[str] = []
    for path in iter_python_files(root):
        rel = path.relative_to(root).as_posix()
        try:
            sources[rel] = path.read_text(encoding="utf-8", errors="replace")
        except OSError:
            unreadable.append(f"{rel}:0")
    findings, count, skipped = _collect_findings(sources, cfg)
    return [str(item) for item in findings], count, skipped + unreadable


def _report(
    failures: list[str],
    module_count: int,
    skipped: list[str],
    suppressed: dict[str, tuple[int, int]],
) -> int:
    """Print the verdict and return the exit code."""
    # Always name absorbed findings — suppression must be auditable, never look like a dead gate.
    tail = ""
    if suppressed:
        detail = ", ".join(f"{tag} {n}/{total}" for tag, (n, total) in suppressed.items())
        tail = f" (baseline tolerated: {detail})"
    if failures:
        print(f"[BLOCK] structure: {len(failures)} issue(s){tail}", file=sys.stderr)
        for msg in failures:
            print(f"  - {msg}", file=sys.stderr)
        if skipped:
            print(f"  ({len(skipped)} module(s) skipped for syntax errors: {skipped[:5]})", file=sys.stderr)
        return 1

    print(
        f"[PASS] structure: {module_count} module(s) "
        f"(cycles/fanout/functions/nesting/classes/stubs/vacuous-tests).{tail}"
    )
    return 0


def run_audit(root: Path) -> int:
    """Full structure audit; returns 0 pass (or skip), 1 fail."""
    cfg = load_config(root)
    failures, module_count, skipped = collect_failures(root, cfg)
    if not module_count:
        print("[SKIP] structure: no Python modules found; native project tools must take over.")
        return 0
    failures, suppressed = apply_baseline_tolerance(failures, cfg)
    return _report(failures, module_count, skipped, suppressed)


def _snapshot(root: Path, sha: str) -> tuple[dict[str, str], str | None]:
    config_path = CONFIG_PATH.as_posix()
    entries = read_snapshot(root, sha, lambda rel: rel == config_path or _is_python_path(PurePosixPath(rel)))
    config = None
    if config_path in entries:
        mode, blob = entries.pop(config_path)
        if mode not in {b"100644", b"100755"}:
            raise StructureError(f"{config_path} must be a regular file")
        config = blob.decode("utf-8")
    sources = {
        rel: blob.decode("utf-8", errors="replace")
        for rel, (mode, blob) in entries.items() if mode in {b"100644", b"100755"}
    }
    return sources, config


def run_delta(root: Path, base_ref: str) -> int:
    """Ignore old finding identities under the base commit's effective rules."""
    try:
        base, head = resolve_commit(root, base_ref), resolve_commit(root, "HEAD")
        require_ancestor(root, base, head)
        before, policy = _snapshot(root, base)
        after, proposed_policy = _snapshot(root, head)
    except (SnapshotError, UnicodeError, OSError) as exc:
        raise StructureError(str(exc)) from exc
    cfg = _parse_config(policy)
    old, _, skipped_base = _collect_findings(before, cfg, cycle_edges=True)
    current, count, skipped_head = _collect_findings(after, cfg, cycle_edges=True)
    if skipped_base or skipped_head:
        raise StructureError(f"cannot compare unparsed Python: base={skipped_base[:5]}, HEAD={skipped_head[:5]}")
    if _parse_config(proposed_policy) != cfg:
        print("[NOTICE] structure policy changed in HEAD; this comparison uses the base policy. Review changes separately.")
    budget = Counter(item.key for item in old)
    added = []
    for item in current:
        if budget[item.key]:
            budget[item.key] -= 1
        else:
            added.append(item)
    comparison = f"{base[:12]}..{head[:12]}"
    if added:
        print(f"[FAIL] structure delta ({comparison}): {len(added)} new finding(s)", file=sys.stderr)
        for item in added:
            print(f"  - {item}", file=sys.stderr)
        return 1
    print(f"[PASS] structure delta ({comparison}): {count} Python module(s), no new findings")
    return 0


def _baseline_counts(root: Path) -> dict[str, int]:
    """Measure every default class with tolerance disabled — the raw debt, self-measured."""
    zero = {**DEFAULTS, **{key: 0 for key in RATCHET_KEYS.values()}}
    failures, _, _ = collect_failures(root, zero)
    counts = {key: 0 for key in RATCHET_KEYS.values()}
    for msg in failures:
        key = RATCHET_KEYS.get(msg.split(" ", 1)[0])
        if key:
            counts[key] += 1
    return counts


def _git_head_sha(root: Path) -> str:
    try:
        proc = subprocess.run(
            ["git", "rev-parse", "--short", "HEAD"], cwd=root,
            capture_output=True, text=True, encoding="utf-8", errors="replace", check=False,
        )
        return proc.stdout.strip() if proc.returncode == 0 else "unknown"
    except FileNotFoundError:
        return "unknown"


def emit_baseline(root: Path) -> int:
    """Write measured counts + provenance into data/repo_structure.json."""
    counts = _baseline_counts(root)
    existing = load_config(root)
    payload = {key: counts[key] for key in RATCHET_KEYS.values()}
    # Preserve opt-in settings and thresholds verbatim; only allowed_* are regenerated.
    for key, value in existing.items():
        if key not in payload and key not in ("_provenance",):
            payload[key] = value
    payload["_provenance"] = {
        "measured_at_commit": _git_head_sha(root),
        "note": "Self-measured by --emit-baseline; allowed_* may only decrease (see --ratchet-guard).",
    }
    path = root / CONFIG_PATH
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps(payload, indent=2, ensure_ascii=False) + "\n", encoding="utf-8", newline="\n"
    )
    print(f"[BASELINE] wrote {CONFIG_PATH.as_posix()} at commit {payload['_provenance']['measured_at_commit']}:")
    for key in RATCHET_KEYS.values():
        print(f"  {key} = {counts[key]}")
    return 0


def ratchet_guard(root: Path) -> int:
    """Fail if any allowed_* rose above the value committed at HEAD."""
    try:
        proc = subprocess.run(
            ["git", "show", f"HEAD:{CONFIG_PATH.as_posix()}"], cwd=root,
            capture_output=True, text=True, encoding="utf-8", errors="replace", check=False,
        )
    except FileNotFoundError:
        raise StructureError("ratchet-guard needs git to read the committed baseline") from None
    if proc.returncode != 0:
        raise StructureError(
            f"ratchet-guard: {CONFIG_PATH.as_posix()} not present at HEAD; commit a baseline first"
        )
    try:
        committed = json.loads(proc.stdout)
    except json.JSONDecodeError as exc:
        raise StructureError(f"committed baseline is not valid JSON: {exc}") from exc
    if not isinstance(committed, dict):
        raise StructureError("committed baseline must be a JSON object")
    current = load_config(root)
    raised = [
        f"{key}: {committed.get(key, 0)} -> {current[key]}"
        for key in RATCHET_KEYS.values()
        if current[key] > int(committed.get(key, 0) or 0)
    ]
    if raised:
        print("[BLOCK] structure ratchet violated — allowed_* may only decrease:", file=sys.stderr)
        for item in raised:
            print(f"  - {item}", file=sys.stderr)
        return 1
    print(f"[PASS] structure ratchet intact ({len(RATCHET_KEYS)} classes, no tolerance increase vs HEAD)")
    return 0


def audit_json(root: Path) -> int:
    """Emit findings as JSON on stdout — no human text, so CI can aggregate debt over time."""
    cfg = load_config(root)
    failures, module_count, skipped = collect_failures(root, cfg)
    raw_classes: dict[str, int] = {}
    for msg in failures:
        tag = msg.split(" ", 1)[0]
        raw_classes[tag] = raw_classes.get(tag, 0) + 1
    kept, suppressed = apply_baseline_tolerance(failures, cfg)
    payload = {
        "module_count": module_count,
        "skipped_modules": skipped,
        "verdict": "pass" if not kept else "fail",
        "findings_total": len(failures),
        "findings_reported": len(kept),
        "findings_tolerated": len(failures) - len(kept),
        "by_class": raw_classes,
        "tolerated_by_class": {
            tag: {"absorbed": n, "total": total} for tag, (n, total) in suppressed.items()
        },
        "reported_findings": kept,
    }
    print(json.dumps(payload, ensure_ascii=False, indent=2))
    return 0 if not kept else 1


def explain_config(root: Path) -> int:
    """Print the effective threshold/tolerance set and where it came from (auditability)."""
    cfg = load_config(root)
    path = root / CONFIG_PATH
    print(f"config source: {path.as_posix()} ({'present' if path.is_file() else 'absent — using defaults'})")
    print("effective settings:")
    for key in sorted(cfg):
        print(f"  {key} = {cfg[key]}")
    print(f"ratchet classes: {', '.join(sorted(RATCHET_KEYS.values()))}")
    return 0
