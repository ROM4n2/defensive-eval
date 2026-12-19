---
name: dfs-handoff
description: "Wrap up a working session by reconciling git status and diff with the last verified test receipt, rotating .dfs/handoff.md to .dfs/handoff.prev.md, capturing confirmed session corrections, and emitting a compact continuation card under 100 tokens. NOT for repository maintenance or worktree pruning (use dfs-repo), writing code (use dfs-exec), code review (use dfs-review), or release tagging (use dfs-ship)."
license: MIT
metadata:
  version: 4.2.0
  platforms: linux, macos, windows
  hermes:
    tags: [handoff, session-end, continuation-card, state-reconciliation]
    related_skills: [dfs-exec, dfs-plan, dfs-repo]
    mcp_tools: []
---

# DFS-HANDOFF: Session Reconciliation, Rotation & Continuation Card

Close a working session cleanly by reconciling physical Git state with the last verified test receipt, rotating `.dfs/handoff.md` -> `.dfs/handoff.prev.md`, writing a verified handoff header, and emitting a `<= 100`-token pointer-only continuation card.

> **Hard Boundaries (MUST)**:
> - Never auto-run repository maintenance (`dfs-repo` pruning) or `git push`.
> - All handoff state lives strictly inside the untracked Private Zone `.dfs/` (excluded via `.git/info/exclude`; never add it to the tracked `.gitignore`). Zero tracked project pollution, zero external note systems.
> - **Receipt-Optional**: Record quick checks and independent acceptance separately. If either is missing or stale, mark that field `unverified`; do not upgrade a local quick receipt to acceptance.

---

## The 5-Phase Session Wrap-Up Protocol

### Phase 1: Session Corrections Self-Scan
Scan the session for points where the user redirected approach, constraints, or conclusions:
- Explicit user directives or redirections already given in the session -> record directly as confirmed in `.dfs/handoff.md` and the continuation card's `Corrections` section without triggering another interactive confirmation round-trip.
- Unconfirmed inferences or open items -> write directly to `.dfs/handoff.md` (`Open Risks` / `Remaining`) rather than blocking handoff.
- Durable repository rule edits (e.g. tracked `AGENTS.md`) -> require explicit user confirmation before editing; otherwise note as a recommendation or write `none`.

### Phase 2: Ground-Truth Git & Receipt Reconciliation
Capture physical repository state (read-only):
1. `git branch --show-current`, `git rev-parse HEAD` (`head_sha`), `git status --short`, and `git diff --stat`.
2. Local evidence: reconcile the current tree with the most recent receipt in `<git-dir>/dfs-state.json` (`git rev-parse --git-dir`); record its scope, command, exit, and tree. For independent acceptance, separately record the exact tested commit, command, result, verifier/CI identity and log link. A local acceptance receipt alone does not prove independence.
3. **Reconcile explicitly**: flag every dirty file that no longer matches the plan's declared scope, any protected-path edit (`.github/workflows/**`, `.dfs.toml`, hooks, lockfiles), and any dirty tree that was never verified. If the worktree changed after the last receipt, either run `dfs-cli run` now or record the state as `unverified`.

### Phase 3: Atomic Rotation & `.dfs/handoff.md` Write
1. Confirm isolation: `git check-ignore -v .dfs/handoff.md` succeeds and `git ls-files .dfs/` is empty. If not, add `.dfs/` to `.git/info/exclude` (never to `.gitignore`).
2. Run `dfs-cli handoff rotate` (rolls existing `.dfs/handoff.md` -> `.dfs/handoff.prev.md` if present and rewrites the frontmatter with the current `head_sha` and `branch`).
3. Write the updated `.dfs/handoff.md` using the header and structure in [templates/continuation-card.md](templates/continuation-card.md) — MUST include `head_sha`, `branch`, and `updated_at`, followed by completed work with receipts, remaining work, confirmed corrections, and open risks.

### Phase 4: Emit `<= 100`-Token Terminal Continuation Card
Render the compact card from [templates/continuation-card.md](templates/continuation-card.md) using **pointers only** (never inline raw logs or copy prose from `.dfs/handoff.md`):

| Card Section | Hard Cap | Discipline |
|---|---|---|
| 1. Breakpoint & Git State | `<= 5` lines | Branch, `head_sha`, test receipt or `unverified` |
| 2. Completed vs Remaining | `<= 10` lines | One verb-led line per item |
| 3. Confirmed Corrections | `<= 5` lines | Concise user redirection + status, or `none` |
| 4. Pointers & Resume Prompt | `<= 3` pointers | Point only to `.dfs/handoff.md`, the plan file, and the next `dfs-cli run` target |

### Phase 5: Physical Disk Verification (MUST)
Run `dfs-cli handoff verify` (`exit 0`) to confirm `.dfs/handoff.md` exists on disk, carries a `head_sha` matching the current `HEAD` (short SHA prefixes accepted) and the current `branch`, and is excluded from Git tracking; this checks the handoff file, not test or acceptance status. Never assert artifacts landed without physical verification.

---

## [ANTI] Common Rationalizations & Anti-Patterns

| Rationalization | Real Hazard | Defensive Guard (MUST) |
|---|---|---|
| *"I'll paste the full test output and diff into the continuation card."* | Context bloat defeats the `<= 100`-token resumption budget. | Keep card strictly `<= 100` tokens (~75 words); point to `.dfs/handoff.md`. |
| *"No receipt exists, so I can skip `.dfs/handoff.md`."* | Next session loses verified `head_sha`, dirty-tree state, and corrections. | Receipts are optional; rotate and write `.dfs/handoff.md` with an honest `unverified` marker. |
| *"I'll overwrite `.dfs/handoff.md` directly without rotating."* | Erases the previous breakpoint if the new summary missed a nuance. | Always run `dfs-cli handoff rotate` first. |
| *"The dirty files look fine, so no reconciliation needed."* | Next agent resumes on unverified scope drift. | Compare `git status --short` against the plan scope and the last verified tree hash. |
| *"`.dfs/` is ignored locally, so adding it to `.gitignore` is harmless."* | Pollutes upstream diffs and leaks private workflow tooling. | Exclude strictly via `.git/info/exclude`. |

---

## Checkable Completion Criterion

- `git status --short`, `head_sha`, and the separate local/independent evidence fields (or explicit `unverified` markers) physically reconciled.
- Prior `.dfs/handoff.md` rotated to `.dfs/handoff.prev.md` (if present) and new `.dfs/handoff.md` written with `head_sha` + `branch` + `updated_at`.
- `dfs-cli handoff verify` exited `0` confirming disk presence, header parity with `HEAD`/branch, and Git exclusion.
- Terminal continuation card emitted at `<= 100` tokens with pointers only; zero maintenance/push side effects executed.
