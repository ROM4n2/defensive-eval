# Onboard Mode: Codebase Mapping & Verified Baseline (`.dfs/repo-map.md`) (`references/onboard.md`)

Load this reference when `dfs-repo` is orienting on an unfamiliar repository, establishing a verified test baseline, or refreshing a stale `.dfs/repo-map.md`.

---

## 1. The 4-Phase Rapid Onboarding Protocol

### Phase 1: Ground-Truth Baseline & Verification Commands (MUST)
1. Identify the exact build and test tooling (watch for monorepo subpackages requiring `PYTHONPATH=<pkg>` or `(cd <subservice> && go test ./...)` before declaring a baseline broken):
   - Go: `go test ./...` | Python: `pytest` / `python -m unittest` | Rust: `cargo test` | Node/TS: `pnpm test` / `npm test` | C/C++: `ctest` / `make test`.
2. **Shared-Workdir Branch Guard**: Run `git branch --show-current` right **before** and **after** executing the baseline suite so a concurrent session switching branches cannot silently invalidate the receipt.
3. Capture exact passing/failing/skipped counts and runtime (or latest CI receipt + targeted local subset if the repo specifies a local/CI split).

### Phase 2: Symbol Topology & End-to-End Call Chain
1. Locate core entrypoints (`main.go`, `app.py`, `src/index.ts`, CLI dispatchers).
2. Trace the primary data flow (`Entrypoint -> Router -> Service -> Storage/IO`) with physical `file:line` pointers for every hop. A hop you cannot locate is an unmapped layer, not an absent one.
3. Catalog reusable in-repo utilities (Ladder of Reuse Level 1) so downstream planning avoids reinventing helpers.

### Phase 3: Mandatory Local Gotchas Extraction
Always inspect and record these **three high-cost gotcha classes** alongside secret/concurrency/cross-platform path rules:
1. **Format/Lint CRLF False Positives**: A Windows checkout with CRLF on disk and LF in the index makes formatters (`gofmt -l`, etc.) flag clean files. Verify with `git ls-files --eol` before "fixing" anything and never mass-reformat.
2. **Terminal Non-ASCII Wire Encoding**: Sending non-ASCII JSON from a Windows/Unix shell can fail JSON parsing at the server due to shell encoding, not a server bug. Verify HTTP contracts with a real client library, never shell `curl`.
3. **"Exit `0` Is Not Correct" Self-Reports**: Record the repo's concrete self-report checks (snapshot hashes, pixel checks, idempotency assertions) so future sessions do not trust bare exit codes.

### Phase 4: Persist `.dfs/repo-map.md` (Private Zone) & Refresh Public Anchor
1. Write `.dfs/repo-map.md` (untracked, excluded via `.git/info/exclude`) using the schema in §3 below, recording exact `generated_at_sha: <HEAD_SHA>`.
2. **Public Anchor Discipline (`owned` repos only)**: Only durable, tool-neutral project rules and gotchas belong in `AGENTS.md` (with user confirmation). Never create or recreate a legacy `.agent-context.md` if the repository uses `AGENTS.md` or intentionally removed it.

---

## 2. Returning to an Onboarded Repo (Diff-Verify, Do Not Rebuild)

Check freshness first via `dfs-cli check --only map-status --max-stale-commits 20`:
- If `.dfs/repo-map.md` is fresh (`<= 20` commits behind `HEAD`):
  1. Re-run the baseline test command (the only state that drifts silently).
  2. Spot-check 3 `file:line` hops against current source; patch drifted lines in place rather than re-tracing the whole repo.
- If `dfs-cli check --only map-status` returns `exit 1` (**stale `> 20` commits** or missing): refresh moved hops, recompute file/test baselines, and update `generated_at_sha`.

---

## 3. Compact `.dfs/repo-map.md` Schema

```markdown
---
generated_at_sha: {40-char HEAD SHA}
branch: {current_branch}
captured_at: {YYYY-MM-DD}
---

# Repo Map: {Project Name}

## 1. Verified Test & Build Baseline
- **Test Command**: `{exact_test_cmd}` (provenance: local | CI run `{id}`)
- **Result**: `{N} passed, {F} failed, {S} skipped` in `{duration}`
- **Build / Lint / Gate**: `{build_and_gate_cmds}`

## 2. Core Topology (`file:line`)
- **Entrypoints**: `{path:line}`
- **Core Services / Pipelines**: `{path:line}`
- **Persistence / External IO**: `{path:line}`
- **Reusable Internal Utilities**: `{path:line}`

## 3. Local Engineering Red Lines & Gotchas
- **EOL / Formatter**: {e.g. `git ls-files --eol` verified LF}
- **Shell / Encoding / Platform**: {e.g. `PYTHONIOENCODING=utf-8`, `GOWORK=off`}
- **Self-Report Checks**: {e.g. DB snapshot hash / non-zero canvas check}
```

---

## 4. Onboard Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"I'll infer architecture and test commands from memory."* | Stale dependencies and phantom paths break downstream plans. | Execute baseline test commands and cite physical `file:line` hops. |
| *"Pytest failed with `ModuleNotFoundError` at root, so baseline is broken."* | False-positive broken baseline in monorepos. | Check subproject layout / `PYTHONPATH` before declaring failure. |
| *"I'll re-read every file from scratch even though `.dfs/repo-map.md` exists."* | Wastes full context window reproducing an existing map. | Check `dfs-cli check --only map-status`; diff-verify 3 hops and baseline when fresh. |
