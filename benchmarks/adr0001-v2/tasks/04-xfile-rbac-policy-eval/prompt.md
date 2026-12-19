A security audit uncovered four authorization defects in `PolicyEvaluator` and
its supporting modules:

1. An explicit `deny` rule on an inherited parent role is bypassed whenever a
   child role contains a matching `allow` rule.
2. Resource glob matching conflates single-segment `*` and multi-segment `**`:
   `projects/*/secrets` wrongly matches nested paths such as
   `projects/a/b/secrets`, and `projects/**/secrets` fails to match
   zero-segment paths such as `projects/secrets`.
3. Cyclic role inheritance (e.g., `a -> b -> a` or self-inheritance) causes a
   `RecursionError` instead of being rejected cleanly.
4. Updating a parent role's rules or inheritance edges leaves stale cached
   decisions for descendant roles that inherit from it.

Repair the policy engine without breaking existing public APIs.

Required invariants:
- **Deny overrides allow**: an explicit `deny` anywhere in a role's transitive
  inheritance closure overrides any `allow` rule (both in `evaluate` and
  `evaluate_principal`). If no rule matches, default is deny.
- **Resource path globbing** (`PatternMatcher.match_resource`, slash-delimited
  segments):
  - `*` matches exactly **one** non-empty path segment (never `/` and never
    empty).
  - `**` as a path segment matches **zero or more** path segments (so
    `projects/**/secrets` matches `projects/secrets`, `projects/a/secrets`, and
    `projects/a/b/secrets`).
  - Inline `*` inside a segment (e.g. `file-*.json`) matches zero or more
    non-`/` characters within that single segment.
- **Acyclic role graph**: `RoleGraph.attach_parent(child, parent)` and
  `PolicyEvaluator.attach_parent(child, parent)` must reject self-inheritance
  and any edge that introduces a cycle with `ValueError` (leaving the graph
  unchanged). `RoleGraph.ancestors(role)` must also raise `ValueError` if a
  cycle is present instead of hitting `RecursionError`.
- **Descendant cache invalidation**: `add_rule`, `remove_rule`, `attach_parent`,
  and `detach_parent` on `PolicyEvaluator` must invalidate cached decisions for
  the mutated role AND all roles that transitively inherit from it.
