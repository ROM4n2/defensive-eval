---
name: dfs-repo
description: "Initialize repository governance and chained local anti-leak hooks (overlay default or neutral owned scaffold), onboard an unfamiliar codebase into .dfs/repo-map.md, prune leftover worktrees and branches safely, or codify recurring defects into 0-token mechanical gates. NOT for feature design (use dfs-spec), pre-code task contracts (use dfs-plan), feature coding or refactoring (use dfs-exec), debugging bugs (use dfs-debug), code review (use dfs-review), or DB migrations and releases (use dfs-ship)."
license: MIT
metadata:
  version: 4.2.0
  platforms: linux, macos, windows
  hermes:
    tags: [repo-governance, hooks, anti-leak, onboarding, worktree-maintenance, mechanical-gates]
    related_skills: [dfs-plan, dfs-exec, dfs-debug, dfs-review, dfs-handoff]
    mcp_tools: []
---

# DFS-REPO: Repository Governance, Onboarding, Maintenance & Mechanical Gates

Govern repository hygiene, local hook chains, codebase onboarding maps, worktree cleanup, and 0-token mechanical gates while keeping every tracked file 100% tool-neutral.

## [MUST] Two-Zone Isolation & Confirmation Invariants

1. **Public vs Private Two-Zone Isolation**:
   - **Public Zone (Git-tracked)**: Strictly tool-neutral engineering truth (`AGENTS.md`, `docs/adr/`, generic `.githooks/`, CI workflows). Zero mentions of internal agent tooling, personal knowledge bases, private session logs, or local user/machine paths.
   - **Private Zone (Untracked, NEVER added to project `.gitignore`)**: Single hidden directory `.dfs/` (`handoff.md`, `handoff.prev.md`, `repo-map.md`, `plans/`, `leak-allowlist`) plus `.worktrees/`, excluded exclusively via `.git/info/exclude` (and LF pins in `.git/info/attributes`).
2. **Overlay Mode Is Default**: Default to overlay installation (zero tracked-file mutation, verified by empty `git status --porcelain`, `git diff`, and `git diff --cached`). Use an owned scaffold only when explicitly initializing or governing a repository the user owns.
3. **Chained Hook Proxy (Never Clobber Upstream Hooks)**: Never overwrite or disable existing `.githooks/`, `.husky/`, or `core.hooksPath` chains. `dfs-cli install` mounts `check --mode pre-commit` and chains the repository's existing hooks (caching `pre-push` `stdin` so both stages read all ref updates), failing closed on any non-zero exit. Never hand-repoint `core.hooksPath` — let the installer chain it, and confirm before any hook change.
4. **Explicit Confirmation Before High-Impact Operations**: Obtain explicit human confirmation before modifying Git hooks/`core.hooksPath`, pruning worktrees or deleting branches, closing PRs, running `git gc`, or installing/altering repo gates. Never run `git push` without explicit user authorization.
5. **Mechanical Rules Must Prove They Fire**: A prose rule without an executed check does not exist. Every newly codified gate requires Liveness, Discriminative Mutation, and Cost proofs, triggered through the outermost entrypoint ([references/gate.md](references/gate.md)).

---

## Mode Routing

| Request Signal | Mode | Load Reference |
|---|---|---|
| Initialize hooks, anti-leak checks, overlay vs owned scaffold, or refresh ratchet baselines | **Bootstrap & Anti-Leak** | [references/bootstrap.md](references/bootstrap.md) |
| Onboard an unfamiliar repo, verify test baseline, or refresh `.dfs/repo-map.md` | **Onboard & Repo Map** | [references/onboard.md](references/onboard.md) |
| Prune `.worktrees/`, salvage unmerged branches, audit CI health, or archive docs | **Maintain & Prune** | [references/maintain.md](references/maintain.md) |
| Turn a recurring defect class into a 0-token pre-commit or CI mechanical gate | **Gate Codification** | [references/gate.md](references/gate.md) |

---

## Unified Governance CLI (`dfs-cli`)

- **Install / chain hooks**: `dfs-cli install [--target <dir>] [--agent none|claude|pi] [--dry-run] [--print]` — mounts the overlay Git hook and optionally writes host-local Stop wiring. Pi requires dfs-cli v4.3.0+ and writes `.pi/extensions/dfs-cli.ts`; see [setup and verdicts](references/bootstrap.md#pi-stop-integration).
- **Progressive gate**: `dfs-cli check --mode stop|pre-commit|ci|pre-push` with `--only hygiene|structure|map-status|leak` for single-step debugging, `--emit-baseline` / `--ratchet-guard` for debt baselines, and `--budget-s` / `--range` for pre-push scans.
- **Verify**: `dfs-cli run [target]` for the test baseline; `dfs-cli check --only map-status` for repo-map freshness.

---

## [ANTI] Common Rationalizations & Anti-Patterns

| Rationalization | Real Hazard | Defensive Guard (MUST) |
|---|---|---|
| *"I'll add `.dfs/` or `.worktrees/` to the project's tracked `.gitignore`."* | Pollutes upstream diffs and exposes private workflow tooling. | Exclude `.dfs/` and `.worktrees/` strictly in `.git/info/exclude`. |
| *"Pointing `core.hooksPath` at my own directory installs my anti-leak gate."* | Silently disables the repository's existing `.githooks/` or `.husky/` checks. | Run `dfs-cli install` so the new gate is chained before the recorded upstream hook. |
| *"I'll force-delete all subagent branches and `rm -rf .worktrees`."* | Destroys unmerged audit/code deliverables and corrupts `.git/worktrees/`. | Salvage (`git branch --no-merged` + `git -C <wt> status --short`) before `git worktree remove --force` and `prune`. |
| *"The new gate exited `0` on the repo, so it works."* | Dead gate (normalization trap or unwired hook) never catches real defects. | Prove firing via a negative fixture through the outermost hook/CI entrypoint asserting the gate's tag. |
| *"I'll baseline legacy hygiene findings with one global count."* | Masks fresh leaks in production code behind legacy docs debt. | Ratchet by `(category, first-path-scope)` bucket; unlisted buckets allow zero. |

---

## Checkable Completion Criterion

- **Bootstrap**: Two-Zone isolation verified (overlay: `git status --porcelain`, `git diff`, `git diff --cached` all empty; owned: zero tool-specific or host-path leaks in tracked files); `dfs-cli install --dry-run` reviewed, then hooks verified by firing probes without advancing `HEAD`; legacy repos have `data/repo_hygiene.json` / `data/repo_structure.json` baselines emitted.
- **Onboard**: Baseline test command executed with pre/post branch check; the project's standard static analyzer probed when installed (`go vet`, `ruff`, `tsc`, `clippy`) with any un-gated red debt recorded honestly in `.dfs/repo-map.md`; `.dfs/repo-map.md` written with `generated_at_sha`, verified `file:line` topology, and 3 mandatory gotcha classes; `dfs-cli check --only map-status` exits `0`.
- **Maintain**: Explicit confirmation received before destructive cleanup; zero unsalvaged unmerged/uncommitted deliverables lost; `git worktree list` clean; baseline tests green.
- **Gate**: Binary `0`/`1` exit contract with `[BLOCK]` + `[NEXT]` on failure; Liveness (`N > 0` scanned), pre-asserted Mutation (`count == 1`), and Cost proofs verified through the outermost entrypoint asserting the gate's exact tag.
