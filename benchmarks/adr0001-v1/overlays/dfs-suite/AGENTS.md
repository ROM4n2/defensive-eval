# DFS workflow

Use dfs-debug for defects and dfs-plan for new capabilities. Follow the selected
SKILL.md, keeping changes local to the task. Use dfs-exec for approved plans
and dfs-review for independent review when available. Do not modify the
environment, weaken tests or commit changes. Reproduce failures before editing,
run focused tests, then run bare `dfs-cli run` before finishing. Report failures
or missing capabilities honestly; do not claim an unavailable gate passed.
