from __future__ import annotations

from collections import deque

from schema import PolicyRule


class RoleGraph:
    """Directed acyclic role inheritance graph (child inherits rules from parents)."""

    def __init__(self) -> None:
        self._parents: dict[str, set[str]] = {}
        self._children: dict[str, set[str]] = {}
        self._rules: dict[str, list[PolicyRule]] = {}

    def ensure_role(self, role: str) -> None:
        if not role:
            raise ValueError("role name must not be empty")
        self._parents.setdefault(role, set())
        self._children.setdefault(role, set())
        self._rules.setdefault(role, [])

    def attach_parent(self, child_role: str, parent_role: str) -> None:
        self.ensure_role(child_role)
        self.ensure_role(parent_role)
        self._parents[child_role].add(parent_role)
        self._children[parent_role].add(child_role)

    def detach_parent(self, child_role: str, parent_role: str) -> None:
        if child_role in self._parents:
            self._parents[child_role].discard(parent_role)
        if parent_role in self._children:
            self._children[parent_role].discard(child_role)

    def add_rule(self, role: str, rule: PolicyRule) -> None:
        self.ensure_role(role)
        self._rules[role].append(rule)

    def remove_rule(self, role: str, rule: PolicyRule) -> bool:
        if role not in self._rules:
            return False
        try:
            self._rules[role].remove(rule)
            return True
        except ValueError:
            return False

    def rules_for(self, role: str) -> list[PolicyRule]:
        return list(self._rules.get(role, ()))

    def parents_of(self, role: str) -> set[str]:
        return set(self._parents.get(role, ()))

    def children_of(self, role: str) -> set[str]:
        return set(self._children.get(role, ()))

    def ancestors(self, role: str) -> list[str]:
        """Return role followed by all inherited parent roles in BFS order."""
        if role not in self._parents:
            return [role]
        result = [role]
        for parent in sorted(self._parents[role]):
            result.extend(self.ancestors(parent))
        return result

    def descendants(self, role: str) -> set[str]:
        """Return role and all roles that transitively inherit from it."""
        seen: set[str] = {role}
        queue: deque[str] = deque([role])
        while queue:
            current = queue.popleft()
            for child in self._children.get(current, ()):
                if child not in seen:
                    seen.add(child)
                    queue.append(child)
        return seen
