# Handoff File Header & Continuation Card (`templates/continuation-card.md`)

## 1. `.dfs/handoff.md` Header & Structure (Written to Disk After Rotation)

```markdown
---
head_sha: {40-char HEAD SHA}
branch: {git_branch}
updated_at: {YYYY-MM-DDTHH:MM:SS}
---

# Session Handoff: {Project Name}

## Ground-Truth State
- **Git**: `{branch}` @ `{short_sha}` | Working tree: `{clean | N modified, M untracked}`
- **Local Check**: `quick | local acceptance | unverified`; command, result, tree hash
- **Independent Acceptance**: `passed | failed | unverified`; tested commit SHA, command/job, result, verifier and log link
- **Plan**: `{plan file path or "inline contract, no file"}`

## Completed (With Evidence)
- {Verb + artifact + receipt}

## Remaining & Next Action
- {Exact next step and entry file/symbol}

## Confirmed Session Corrections
- {Confirmed correction, or "none"}

## Open Risks / Blockers
- {Risk or "none"}
```

---

## 2. Terminal Continuation Card (`<= 100` Tokens / ~75 Words — Pointers Only)

```markdown
### Breakpoint
- `{branch}` @ `{short_sha}` | Quick: `{result | unverified}` | Acceptance: `{result | unverified}`

### Done vs Next
- Done: {verb + concise evidence}
- Next: {verb + exact target}

### Corrections
- {concise confirmed correction, or "none"}

### Resume
- State: `.dfs/handoff.md` (prev: `.dfs/handoff.prev.md`) | Plan: `{path or inline}`
> Resume `{project_name}` at `{next_task}`: read `.dfs/handoff.md`, then run `dfs-cli run {next_target}`.
```
