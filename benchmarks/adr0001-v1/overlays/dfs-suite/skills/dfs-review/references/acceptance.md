# Acceptance Evidence at a PR or Handoff Boundary

| Evidence | What it establishes |
|---|---|
| **Quick check**: `dfs-cli run [target]` | A local command passed on one worktree. Record its actual scope, not "all checks passed". |
| **Semantic review**: `dfs-review` against the candidate diff | Findings and a scoped verdict, not an executed acceptance result. |
| **Independent acceptance**: repository CI or a separate Verifier | The repository's required checks passed on the exact tested candidate SHA. Merge authority still follows repository policy and explicit human approval when required. |

## Run acceptance in the verifier's checkout

1. Use a clean, separate checkout of the intended candidate, not the Builder's worktree or copied receipt. Verify the exact SHA with `git rev-parse HEAD`; review any changes to acceptance commands, CI or fixtures against the base. Use the project's trusted execution environment.
2. If the repository uses DFS acceptance, inspect `dfs-cli run --help` for `--acceptance` and `dfs-cli check --help` for `--require-acceptance` **before** using either flag. Check the repository's `[tests].acceptance_command` in `.dfs.toml`. Do not infer support from a version string.
   - **Both options available and the command is configured**: run `dfs-cli run --acceptance` (no target), then `dfs-cli check --require-acceptance` as a standalone check in the same checkout. A nonzero result is a failed or blocked acceptance, never a reason to downgrade to a quick run.
   - **Options unavailable, CLI absent, or no DFS command configured**: run the repository's existing, approved acceptance command or inspect trusted CI on the tested candidate. Do not invoke the unsupported flags or change configuration. If no acceptance command or matching CI evidence exists, report `unverified`. This path does not create a DFS acceptance receipt.
3. Record the tested commit SHA, exact command/job, exit/result, verifier or CI run, and log link. If CI tested a synthetic merge SHA, report that SHA and its relation to the PR; do not relabel it as the head SHA. If the candidate or criteria change, obtain new evidence. A locally valid acceptance receipt checks tree and command, not who ran it; independence comes from the actual verifier.

For an existing dfs-flow run, consume its exact-SHA Verifier result instead of creating another dispatch loop. Report semantic review and acceptance separately even when both are green.
