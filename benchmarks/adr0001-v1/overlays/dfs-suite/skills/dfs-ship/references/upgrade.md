# Upgrade Mode: Dependency Risk & Intermediate Hop Impact Analysis (`references/upgrade.md`)

Load this reference when `dfs-ship` is assessing a library, framework, or runtime dependency upgrade before touching manifests or lockfiles.

---

## 1. Verification-Before-Manifest Invariant (MUST)

> **NO manifest (`package.json`, `go.mod`, `Cargo.toml`, `pyproject.toml`) or lockfile shall be edited before every intermediate release in `[v_old..v_new]` is audited and every breaking delta is mapped to physical `file:line` call sites or a zero-hit grep proof.**

---

## 2. The 4-Phase Upgrade Protocol

`Phase 1: Version Span` -> `Phase 2: Upstream Delta Catalog` -> `Phase 3: Call-Site Mapping` -> `Phase 4: Hop Ladder & Handoff to dfs-plan`

### Phase 1: Package & Version Range Discovery
1. Inspect manifest and lockfile (`go.mod` / `go list -m all`, `package.json` + lockfile, `pyproject.toml`/`poetry.lock`, `Cargo.toml`/`Cargo.lock`).
2. Emit exact tuple: `(package, v_old, v_new, [all intermediate minor & major releases])`.

### Phase 2: Upstream Changelog & Breaking Delta Catalog
1. Query `context7` and `fetch` official `CHANGELOG.md`, GitHub Releases, or vendor migration guides for **every** intermediate release (never only `v_new`, and never skip minor bumps — semver violations are common).
2. Assign each breaking/behavioral shift a unique ID (`BC-01`, `BC-02`, ...) with exact release version:
   - Renamed, deleted, or unexported APIs
   - Signature, return-type, or context-propagation mutations
   - Config schema or default behavior shifts (sync->async, pool limits, TLS minimums)

### Phase 3: Physical Codebase Call-Site Impact Mapping
1. Search the repository (`ripgrep` / AST) for every `BC-xx` symbol; record exact `file:line` pointers.
2. **Binary Zero-Hit Proof**: If a breaking delta is unused, execute and record the exact search command returning zero hits (`exit 1`). Never assume unused without search evidence.
3. Classify severity:
   - **HIGH**: Compile/runtime breakage, removed API, mandatory signature change.
   - **MED**: Deprecated API removed in a later hop, config or behavior shift.
   - **LOW**: Transitive/internal shift, typing/doc adjustment.

### Phase 4: Intermediate Hop Ladder & Handoff to `dfs-plan`
- When crossing major versions, plan intermediate hops (`v_old -> v_intermediate [clear deprecations green] -> v_new [apply breaking changes]`).
- Deliver the Impact Report (§4) with zero placeholders and hand off to `dfs-plan` (require explicit user confirmation before any manifest edits).

---

## 3. Worked Example — Client Library Upgrade (`v1.3.0 -> v2.1.0`)

1. **Span**: `github.com/example/httpclient` `v1.3.0 -> v2.1.0`; intermediate releases `[v1.4.0, v2.0.0, v2.1.0]`.
2. **Breaking Catalog**:
   - `BC-01` (`v1.4.0`): Added `DoWithContext(ctx, req)`; deprecated `Do(req)`.
   - `BC-02` (`v2.0.0`): Removed `Do(req)`; `Client` requires options builder.
3. **Impact Surface**:
   - `internal/gateway/fetcher.go:34` — `Do(req)` (**HIGH**).
   - `pkg/auth/client.go:82` — raw `Client{}` literal (**HIGH**).
   - Zero-hit proof: `rg 'LegacyTransport'` returned `exit 1` (0 matches).
4. **Hop Ladder**: Hop 1 `v1.4.0` (migrate to `DoWithContext`, tests green) -> Hop 2 `v2.1.0` (adopt options builder, full regression green) -> hand off to `dfs-plan`.

---

## 4. Compact Impact Report Schema

```markdown
# Dependency Upgrade Impact Report: {package} ({v_old} -> {v_new})

> **Ecosystem**: [Go / Python / Node / Rust] | **Risk**: [HIGH / MED / LOW] | **Date**: YYYY-MM-DD

## 1. Version Span & Motivation
- **Intermediate Releases Audited**: `[v_old, ..., v_new]`
- **Motivation**: [Security / EOL / Feature] | **Cost of Skipping Hops**: [Why direct jump is unsafe or safe]

## 2. Breaking Delta Catalog
| ID | Version | Upstream Change | Migration Guidance |
|---|---|---|---|
| BC-01 | v1.5.0 | `Client.Execute()` renamed to `Client.Do()` | Update call sites |

## 3. Codebase Impact Surface (`file:line` or Zero-Hit Receipt)
| Location / Proof | Symbol | Severity | Remediation |
|---|---|---|---|
| `internal/client/http.go:45` | `Client.Execute` | HIGH | Switch to `Client.Do(ctx, req)` |
| `rg 'OldHook'` -> exit 1 (0 hits) | `OldHook` | NONE | Verified unused |

## 4. Hop Migration Ladder & Verification Gate
1. **Hop 1 (`v_old -> v_mid`)**: Clear deprecations; run `{baseline_test_cmd}` (0 deprecation warnings).
2. **Hop 2 (`v_mid -> v_new`)**: Apply breaking changes + lockfile bump; run `{targeted_and_full_test_cmd}`.
- **Rollback Trigger**: [Any regression or 5xx spike] -> **Next Step**: Hand off to `dfs-plan`.
```

---

## 5. Upgrade Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"It's only a minor bump, so I'll skip changelogs."* | Real packages routinely ship breaking shifts in minor versions. | Audit every release in `[v_old..v_new]` regardless of semver tier. |
| *"I read only the final `v2.0` notes."* | Deprecations and behavior shifts introduced in `v1.x` are missed. | Enumerate and inspect every intermediate release. |
| *"We probably don't call that removed method."* | Guesswork causes runtime panics. | Require either a `file:line` hit or a zero-hit grep receipt. |
