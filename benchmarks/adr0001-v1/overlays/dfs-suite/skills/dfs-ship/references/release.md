# Release Mode: Pre-Flight Audit, Changelog, Tagging & Post-Release Gate (`references/release.md`)

Load this reference when `dfs-ship` is cutting a semantic version release, drafting release notes/changelogs, tagging, or recovering from a failed post-tag pipeline.

---

## 1. The 5-Stage Release Lifecycle

`Stage 1: Pre-Flight Audit` -> `Stage 2: Version Bump & Changelog` -> `Stage 3: Notes & 4-Axis Rollback` -> `Stage 4: Atomic Tag & Push` -> `Stage 5: Post-Release Verification`

### Stage 1: Pre-Flight Conformance Audit (Exact Commit)
Any commit made after audit re-opens audit. Verify on the exact `HEAD` to be tagged:
1. **Clean Tree**: `git status --porcelain` is completely empty.
2. **Exact CI Command & Target-Set Parity**: Run exact test, lint, and packaging/smoke commands copied from `.github/workflows/*.yml`. Record full output — NEVER pipe pass/fail summaries through `head`/`tail` (hides failures and masks exit codes).
3. **Gate Coverage & Skip Audit**: Run `dfs-cli check --mode ci` (exit `0`) as the authoritative repo gate, then list every additional gate and its actual coverage surface (a smoke build does not cover unit tests; N platform jobs cover only their own platform). Record `N passed / M skipped` with explicit skip reasons; investigate any unexplained skip increase.
4. **Security & Version SSOT Audit**: Run ecosystem audit (`govulncheck`, `pip-audit`, `cargo audit`, `npm audit`) or log missing scanner as an explicit gap. Enumerate every version surface (manifest, mobile `versionCode`, cache-buster, UI label, badges) and confirm derivation from one source of truth.

### Stage 2: Version Bump & Curated Changelog
1. Read the release range directly: `git log <last-tag>..HEAD --oneline` (fall back to `git log --oneline -n 50` on a first release) and group commits by Conventional Commit type (`feat`, `fix`, `perf`, `refactor`, `docs`, `chore`), promoting any `BREAKING CHANGE:` footer or `!` marker to a Breaking Changes entry.
2. Hand-curate `CHANGELOG.md` per repository conventions, inserting the new section above the previous release heading without clobbering it; breaking API/data changes strictly mandate a **MAJOR** bump. Bump all version SSOT surfaces.

### Stage 3: Known Limitations & 4-Axis Rollback Brief
Document **Known Limitations** (what this release does NOT fix, plus exact meaning of any moved metric) and a **4-Axis Rollback Brief** (every axis MUST carry a concrete command or explicit `N/A because ...`):
1. **Artifact / Code**: Previous package version + whether downgrade is possible (note one-way mobile `versionCode` requires uninstall/reinstall and data-loss warning).
2. **Data**: Any data directory/format migration + manual restore step and backup path.
3. **Schema**: Additive (N-1 readable) vs destructive (`migration down` + PITR restore).
4. **Config / Channel**: Registry tag, distribution channel, or secret rotation step.

### Stage 4: Atomic Tagging & Push (Requires Explicit Human Confirmation)
1. Commit bump (`chore(release): vX.Y.Z`).
2. Create an **annotated** tag (`git tag -a vX.Y.Z -m "Release vX.Y.Z"`) sitting directly on the bump commit.
3. Push branch and tag ONLY after explicit user authorization; immediately capture the triggered pipeline run ID.

### Stage 5: Post-Release Verification (Do NOT Stop at the Tag)
1. **Single Non-Blocking Check**: Query pipeline status once (`gh run view <id>`), report run ID, per-job state, expected duration, and hand control back — **NEVER** hold the session hostage in a 20–40 minute `sleep` poll loop.
2. **Red Producer = Orphan Tag**: If any producer job fails, the publish step is typically skipped (tag exists, no Release does) -> follow §2 Recovery Runbook.
3. **Verify Published Assets**: Check exact asset count, filenames, non-zero sizes, and signing/content gates (3 of 4 assets is a silent failure).
4. **Complete Release Notes**: Pipeline-generated release bodies are often static boilerplate; inspect `gh release view <tag> --json body`, append highlights + Known Limitations via `gh release edit <tag> --notes-file <file>`, and re-read to verify.
5. **Repo Metadata Reconciliation**: Audit `README.md` / architecture docs against physical reality (counts, CLI flags, feature tables) and verify repo description/homepage/topics (`gh repo view`). Record the release event in `CHANGELOG.md` / `dfs-handoff` and output the final summary card.

---

## 2. Post-Tag Failure Recovery Runbook (When Tag Exists & Pipeline Is Red)

1. **Never blind re-run or blind re-tag**: Prove whether the failure is a transient flake or a deterministic defect.
2. **Fix deterministic defects on a new commit**: Treat test/gate failures as release blockers.
3. **Re-cutting a tag requires explicit human approval** AND all 3 safety preconditions: (a) no Release published, (b) nobody downloaded/installed the artifact, (c) no one-way counter (`versionCode`) was distributed.
4. **Safe re-cut sequence**: `git push origin :refs/tags/vX.Y.Z` -> `git tag -d vX.Y.Z` -> re-tag fix commit (`git tag -a`) -> push tag -> re-run Stage 5 Post-Release Gate.
5. **Already consumed**: Never re-cut — ship the fix as the next `PATCH` release.

---

## 3. Compact Release Entry Schema

```markdown
## [v{X.Y.Z}] - {YYYY-MM-DD}

### Features / Bug Fixes / Performance / Security
- **{scope}**: {curated description} (`{short_sha}`)

### Breaking Changes
- **{component}**: {breaking change + migration path, or "None"}

### Known Limitations
- {Explicitly state what is not fixed or what metric changes do not promise}

### Rollback Procedure
1. **Artifact**: {downgrade command / one-way warning}
2. **Data**: {data restore step or N/A because ...}
3. **Schema**: {additive / down-migration + PITR}
4. **Config / Channel**: {channel revert or N/A because ...}
```

---

## 4. Release Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"Three platforms are green; ship it."* | Untested fourth platform ships broken artifacts. | Audit per-platform coverage; fix red jobs rather than skipping. |
| *"The pipeline's default release body is fine."* | Users miss breaking changes, limitations, and missing assets. | Verify asset counts/sizes and patch boilerplate notes via `gh release edit`. |
| *"I'll poll CI in a sleep loop until it finishes."* | Wastes 20–40 minutes of the user's turn. | Run one status check, report run ID + next step, and hand back control. |
