# Bootstrap Mode: Two-Zone Governance, Hook Chaining & Anti-Leak (`references/bootstrap.md`)

Load this reference when `dfs-repo` is initializing repository governance, installing or auditing hook chains, configuring hygiene/structure ratchets, or running binary anti-leak probes.

---

## 1. Two Modes (`overlay` Default vs `owned` Scaffold)

Always refuse a subdirectory target; governance initializes strictly at repository root.

| Surface | Overlay (Default — Forks / External Repos) | Owned Scaffold (Neutral Public Repo) |
|---|---|---|
| Private runtime state (`.dfs/`, `.worktrees/`) | Listed in `.git/info/exclude` only | Listed in `.git/info/exclude` only (never tracked `.gitignore`) |
| Secret ignores (`.env`, `*.pem`, `*.key`, `credentials.json`, `*.local.json`) | `.git/info/exclude` | Tracked `.gitignore` |
| LF line-ending pins (`*.sh`, hooks) | `.git/info/attributes` | Tracked `.gitattributes` |
| Rules anchor (`AGENTS.md`, 2-line `CLAUDE.md` `@AGENTS.md` pointer) | Never mutates tracked `AGENTS.md`/`CLAUDE.md`; private map lives in `.dfs/repo-map.md` | Tracked, 100% tool-neutral `AGENTS.md` + 2-line `CLAUDE.md` pointer (zero mentions of internal tooling or local paths) |
| Git hooks | `dfs-cli install` chains the recorded upstream hooks | Tracked neutral `.githooks/` + optional overlay proxy |
| Tracked tree after init | `git status --porcelain`, `git diff`, `git diff --cached` all **empty** | Only neutral public files added; zero private or machine-specific artifacts |

- **Never use `--assume-unchanged` or `--skip-worktree`**: they silently reset across branch switches. `.git/info/exclude` and `.git/info/attributes` survive `git checkout -- .` and `git reset --hard`.
- **Never generate legacy rule aliases** (`.agent-rules.md`, `.cursorrules`) — the single source of truth lives in `AGENTS.md` (`CLAUDE.md` is a 2-line `@AGENTS.md` pointer).

---

## 2. Hook Installation: `dfs-cli install` Owns the Chain (MUST)

`core.hooksPath` accepts only one directory. Repointing it by hand silently disables the repository's tracked `.githooks/` or `.husky/` checks.

1. **Preview first**: run `dfs-cli install --dry-run` (or `--print` for the Stop-hook snippet) and show the user exactly which hooks will be mounted and which upstream hooks will be chained.
2. **Install**: `dfs-cli install [--target <dir>] [--agent none|claude|pi]` mounts an **overlay** `pre-commit` hook that calls `dfs-cli check --mode pre-commit` and then forwards to the repository's existing hook, propagating its exit code. The Git hook is kept in repository Git metadata. Host-specific options can also write project-local Stop wiring.
3. **Chaining rules**:
   - Fast local checks run first, then the upstream hook — never the reverse (an upstream failure must not mask a leaked secret).
   - `pre-push` receives refs on `stdin` exactly once; the installer caches `stdin` so both stages read every ref line.
   - **Never skip silently**: if an expected upstream hook is missing, emit an explicit warning to `stderr` so "missing gate" never looks identical to "passed gate".
4. **Protection**: never silently overwrite a project-owned hook. Preserve by default, adopt with explicit confirmation, and print the exact revert command for any `core.hooksPath` change.

---

### Pi Stop integration

Use dfs-cli v4.3.0 or later and preview `dfs-cli install --agent pi --dry-run` before installing. `dfs-cli install --agent pi` writes `.pi/extensions/dfs-cli.ts` in the project; it does not install the skills. Check that Pi trusts the project extension, then reload extensions or restart the session.

In dfs-cli v4.3.0, the Pi extension allows at most one corrective retry. Automation should read the final `[DFS-PI]` verdict from stderr: only `pass` is success; `blocked`, `unavailable`, or a missing marker are not. Pi can exit 0 with a blocked verdict; already streamed output is not withdrawn. This is not the same as the CLI's default three-block directive or independent repository acceptance.

## 3. One Gate, Three Progressive Layers (`dfs-cli check`)

| Layer | Trigger | Covers |
|---|---|---|
| `--mode stop` | Agent `Stop` hook | Protected paths, diff budget, newly added skip markers, tree-hash receipt parity, CLI stop directive (host retry caps differ) |
| `--mode pre-commit` | Git `pre-commit` hook | Staged anti-leak (`[LINE]`, `[NAME]`, `[MAGIC]`, `[EOL]`, `[ABS_PATH]`), `.dfs/` isolation, staged hygiene (`[CONFLICT]`, size/line budgets, host paths, syntax) |
| `--mode ci` | Remote CI | Full-repository hygiene, whole-graph Python AST structure (`[CYCLE]`, `[FANOUT]`, `[FUNC_LEN]`, `[NEST]`, `[CLASS]`, `[STUB]`, `[VACUOUS_TEST]`), repo-map freshness, full leak scan |
| `--mode pre-push` | Optional local pre-push | Commit-diff and commit-message leak scan with a fail-closed `--budget-s` (default `180s`) |

- **Single-step debugging**: `--only hygiene|structure|map-status|leak` runs one layer without the rest.
- **Legacy repos (ratchet)**: never land a gate red on day one. Generate baselines with `dfs-cli check --emit-baseline` (hygiene) and `dfs-cli check --emit-baseline --only structure` (structure), which write `data/repo_hygiene.json` / `data/repo_structure.json`. Enforce monotonic decrease in CI with `--ratchet-guard`; always print absorbed `n/total` visibly — never suppress silently.
- **Exit contract**: binary `0` allow / `1` block. Every block prints `[BLOCK]` (cause) + `[NEXT]` (the exact next action) — follow them verbatim.

---

## 4. Binary Verification Probes (HARD GATE)

A clean-tree exit `0` proves only that the hook did not crash. Run all synthetic probes in an **isolated scratch repository** (`git init` in a temp directory, never mutating a real repository's index or worktree), assembling test tokens at runtime (`'sk-' + '0'*32`, never literal secrets), and drive them **through the installed hook**:

1. Clean tree -> `exit 0`.
2. Synthetic secret -> `exit 1` with `[BLOCK]` naming the leak class on `stderr`.
3. Sensitive filename (`.env`) -> `exit 1` with the `[NAME]` class.
4. Container magic (`0xFEEDFEED` in `cache.dat`) -> `exit 1` with the `[MAGIC]` class.
5. Worktree CRLF in a **staged sibling** executable hook (never overwrite the running hook itself) -> `exit 1` with `[EOL]`.
6. Host path or conflict marker reached **through the hook** -> `exit 1` with `[ABS_PATH]` / `[CONFLICT]`.
7. `git rev-parse HEAD` unchanged after every abort (plus `git status --porcelain`, `git diff`, `git diff --cached` all empty in overlay mode).
