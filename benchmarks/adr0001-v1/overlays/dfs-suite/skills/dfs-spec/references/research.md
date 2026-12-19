# Research Mode: Evidence-Graded External Retrieval (`references/research.md`)

Load this reference when `dfs-spec` needs to survey external libraries, APIs, protocols, benchmarks, or technical trade-offs before locking a design or ADR.

---

## 1. Anti-Fabrication Invariant (MUST)

> Every technical claim MUST carry a verifiable source tier (`A`/`B`/`C`), a resolvable locator (URL, `file:line`, or RFC citation), and a version or access-date pin — otherwise mark it explicitly `UNVERIFIED` and state the blocker. Never fill retrieval gaps with plausible-sounding memory.

### Compile-Time Instincts
- **Anti-Fabrication**: A claim without a locator is `UNVERIFIED`, not a finding.
- **Local-First**: Inspect the repository and pinned lockfiles before spending external requests.
- **Version-Pin**: Any claim about a moving library, spec, or runtime MUST carry a version or date pin, or be dropped.

---

## 2. The 5-Phase Evidence-Graded Loop

`Phase 0: Frame Question` -> `Phase 1: Repo & Context7 First` -> `Phase 2: External Retrieval` -> `Phase 3: Grade Evidence` -> `Phase 4: Synthesize Brief`

### Phase 0: Frame Question & Execution Mode
1. Restate the question as **one falsifiable sentence** and state what counts as an answer.
2. Confirm scope with the human if source boundaries matter (single vendor vs comparative, pinned version vs latest).
3. Tag execution mode: `[HITL]` (scope ambiguity or paywalled/blocked source needs human input) or `[AFK]` (bounded unattended retrieval).

### Phase 1: Repo-Local & `context7` First
1. Check local repository files (`go.mod`, `package.json`, `pyproject.toml`, `docs/adr/`, existing code) to pin exact installed versions and spot existing conventions.
2. Query `context7` (`resolve-library-id` -> `query-docs`) for official version-matched library documentation before general web retrieval.
3. Stop as soon as local code + primary docs fully answer the question.

### Phase 2: External Retrieval (`fetch` / Web Search)
Reach outside only for unanswered gaps. Prioritize sources strictly in order:
1. **Primary artifacts**: official docs, upstream source code, language specs, RFCs, release notes.
2. **Authoritative secondary**: maintainer write-ups, accepted design proposals, official issue trackers.
3. **Community material**: forums, blog posts, third-party tutorials.

Record the exact URL and version or access date for every retrieved claim.

### Phase 3: Grade Every Claim

| Tier | Source Class | Mandatory Proof |
|---|---|---|
| `A` | Primary artifact (official doc, source code, RFC) | Direct quote or code excerpt + locator + version/date pin |
| `B` | Authoritative secondary (maintainer post, release note) | Named author/org + locator + version/date pin |
| `C` | Community material (blog, forum, Q&A) | Locator + explicit warning that it is unverified by vendor |
| `UNVERIFIED` | Not retrieved / blocked | Blocker description; never presented as established fact |

When two sources conflict, report **both** with their tiers and locators — never silently pick one.

### Phase 4: Synthesize Research Brief
Deliver the concise brief below in chat (or save under `docs/specs/` if accompanying an Architectural spec).

---

## 3. Compact Research Brief Schema

```markdown
# Research Brief: {Title}

## 1. Question & Scope
- **Question**: {One falsifiable sentence}
- **In Scope / Out of Scope**: {Included vs excluded boundaries}
- **Version / Date Pin**: {Library/runtime version or YYYY-MM-DD}

## 2. Direct Answer
{1-3 sentence conclusion. If unanswerable from available evidence, state plainly.}

## 3. Claims & Evidence
| # | Claim | Tier | Locator | Version / Date |
|---|---|---|---|---|
| 1 | {Claim} | A / B / C | {URL or file:line} | {Pin} |
| 2 | {Claim} | UNVERIFIED | {Blocker description} | — |

## 4. Conflicts & Gaps
- **Conflicts**: {Source A vs Source B — both reported}
- **Gaps**: {What could not be retrieved and why}

## 5. Architectural Implication
- {Concrete impact on the spec, ADR, or downstream `dfs-plan` contract}

## 6. Retrieval Summary
- Calls made: {repo/context7 N | external M} | Claims: A={a} B={b} C={c} UNVERIFIED={u}
```

---

## 4. Research-Specific Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"A blog post described a workaround; I'll recommend it as best practice."* | Cargo-cult hacks and insecure patterns. | Label community posts Tier C; prefer Tier A/B primary docs. |
| *"Web search returned nothing; I'll synthesize a likely answer."* | Hallucination contaminates downstream architecture. | Mark `UNVERIFIED` with blocker; never synthesize unretrieved facts. |
| *"The topic is broad; I'll dump a 1,000-line overview."* | Context bloat obscures actionable decisions. | Output only the structured Research Brief schema with tier breakdown. |
