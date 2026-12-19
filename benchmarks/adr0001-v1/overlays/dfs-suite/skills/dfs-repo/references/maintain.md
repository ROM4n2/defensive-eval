# Maintain Mode: Worktree Pruning, CI Audit & Consolidation (`references/maintain.md`)

Load this reference when `dfs-repo` is pruning `.worktrees/`, salvaging unmerged branches, diagnosing failing CI pipelines, refreshing baselines, or archiving terminal project branches/docs.

> **Confirmation Gate (MUST)**: Obtain explicit human approval before closing PRs, deleting branches, removing worktrees, running `git gc`, or archiving/consolidating branches. Never run `git push` unless explicitly requested.

---

## 1. The 6-Step Maintenance Protocol

### Step 1: CI/CD Pipeline Health Audit
Inspect failing runs (`gh run list --limit 10`, `gh run view <id> --log-failed`) before changing files:
- **No `jq` on Windows/MSYS**: `jq` is often missing (`exit 127`). Parse `gh run view <id> --json jobs` with Python stdlib `json`.
- **Transient Transport EOF Tolerance**: Do not abort or misclassify transient `gh` TLS/EOF drops as CI failures; back off 15–30 s and retry.
- **Step Separation & Soft External Probes**: Never combine local lint/test with remote network probes in one CI step; mark third-party link/availability probes `continue-on-error: true` so external downtime never blocks deploys.

### Step 2: PR & Remote Branch Backlog Drainage
List stale automated/abandoned PRs (`gh pr list`), confirm with user, close with `--delete-branch`, and run `git fetch --prune origin`.

### Step 3: Worktree Pruning & Unmerged Artifact Salvage (MUST — Salvage First)
Before pruning any worktree, verify no active `dfs-exec` parallel workstream still owns files there. Then execute in strict order:
1. **Salvage committed unmerged work**: `git branch --no-merged <default-branch>` and `git log <default>..<branch> --stat`; cherry-pick valuable reports/fixes before deletion.
2. **Salvage uncommitted child edits**: Neither parent `git status` nor `--no-merged` reveals uncommitted edits inside a worktree. Check `git worktree list` FIRST, then inspect `git -C <wt> status --short` ONLY on paths registered in `git worktree list` (never run `git -C` on unregistered debris — Git walks up and prints the **parent** repo's clean status, causing a fatal false negative!).
3. **Unlink worktrees leaf-first before deleting branches**: Remove nested child worktrees (`.worktrees/A/.worktrees/B`) before outer directories via `git worktree remove --force <wt>` followed by `git worktree prune -v`, then delete branches (`git branch -D ...`).

### Critical Windows / Worktree / Storage Traps
- **Windows NTFS Junctions (`.dfs`, `.venv`)**: Unlink junctions first via `cmd /c rmdir "<worktree>\.dfs"` (NEVER `/s` on a junction, which traverses into the target) before `git worktree remove --force "<worktree>"`. If `git worktree remove` fails with `Filename too long`, it commonly indicates an unremoved junction; only after confirming junctions are unlinked, fall back to `cmd /c rmdir /s /q "\\?\<worktree>"` followed by `git worktree prune`.
- **Per-Worktree `.dfs/` Isolation**: Never share `.dfs/` between Git worktrees through a junction or symlink; each worktree owns isolated `.dfs/` state. Only shared read-only/tool environments such as `.venv` may be linked when needed.
- **Windows File-Lock Exit 255**: `git worktree remove --force` may exit `255` (`Permission denied`) while still deleting `.git/worktrees/<id>`. Check `git worktree list`; if unlisted, proceed to branch deletion and clean empty debris later.
- **Stale CWD Exit 126 Recovery**: If the shell's tracked CWD sat inside a deleted worktree, recreate the empty path from explicit repo-root `workdir` (`mkdir -p <deleted>`), `cd <repo-root>`, then remove the empty dir.
- **Worktree Isolation (`GOWORK=off`)**: Disable workspace resolution inside child worktrees so builds/tests do not hit parent modules.
- **Debris vs Live Worktree**: Directories under `.worktrees/` absent from `git worktree list` and lacking a `.git` file are inert debris.
- **Ignore-Pattern Suffix Re-Check**: After renaming local residue (`*.db.bak-*`), run `git check-ignore -v <path>` and add missing patterns to `.git/info/exclude`.
- **In-Flight Rebase Safety**: If local untracked/unstaged edits block `git rebase`, use `git stash && git rebase origin/<branch> && git stash pop` rather than discarding.
- **`gc.auto` Dormancy on Windows**: Inspect `git count-objects -v`; run plain `git gc` (NEVER `--prune=now`, which can destroy objects owned by active worktrees) and confirm with `git fsck --no-progress`.
- **SQLite / Data Residue Appraisal**: Never `rm -rf` `.test-db-residue-*` or `*.db.bak-*` by name alone. Run read-only `sqlite3` schema and row-count comparison against canonical backups and require confirmation first.
- **Deduplicate `.gitignore`**: Remove duplicate `.worktrees/` lines if a legacy tool appended them; prefer `.git/info/exclude`.

### Step 4: Baseline & Repo-Map Synchronization
Re-run the repo's sanctioned baseline test command (respecting any local/CI split; record provenance next to every number), update `.dfs/repo-map.md` (`generated_at_sha`), and update `AGENTS.md` only for durable neutral rules (never recreating intentionally removed `.agent-context.md`).

### Step 5: Clean Baseline & Line-Ending Contract Verification
Verify `git status` clean and tests green (`exit 0`). In repositories pinning an explicit CRLF contract, verify programmatically after edits that lone-LF count is `0` (`byte == 0x0A` without preceding `0x0D`). Run `git push` ONLY on explicit user request (and pre-check any branch-scope gate with `--range origin/<branch>..<branch>`).

### Step 6: Terminal-Project Branch Consolidation & Link-Aware Doc Archival
- **Branch consolidation**: Fast-forward record branch (`git merge --ff-only`), delete contained branches (`git branch -d`), and for `--no-merged` experiment branches prove *superseded* per file (`git diff --quiet <branch>:<file> <record>:<file>` empty) before tagging `git tag -a archive/<name> <tip> -m "<reason>"` and deleting the branch. Verify every deleted tip remains reachable via `<record>` or `archive/*`.
- **Link-aware archival**: After moving Markdown docs into `archive/`, resolve every relative `](target)` against its pre-move path, map through the move table, re-relativize (skipping trailing-slash-only churn), and assert `broken == 0`. Edit CRLF-contract docs in bytes. Never hand-patch a status field inside a generated file — edit its emitter and re-run it.

---

## 2. Maintenance Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"I ran `git -C .worktrees/foo status` and it looked clean, so I'll delete it."* | If `foo` lacks `.git`, Git reads the parent repo instead (false negative). | Confirm via `git worktree list` and `ls -a` before trusting `git -C`. |
| *"It's named `*.db.bak-*`, so it's disposable junk."* | May hold unique unbackfilled schema or user state. | Compare read-only schema + row counts against canonical backup and confirm first. |
| *"`--no-merged` flagged an experiment branch, so I'll leave it forever or `-D` it blindly."* | Either branch bloat or silent deliverable loss. | Prove byte-identical superseded state -> annotated `archive/<name>` tag -> delete branch. |
| *"I'll hand-edit the status string inside the generated receipt."* | Next regeneration silently reverts the edit. | Modify the emitting script and re-run it. |
