from __future__ import annotations

from cache import DecisionCache
from matcher import PatternMatcher
from roles import RoleGraph
from schema import Decision, PolicyRule


class PolicyEvaluator:
    """Evaluates hierarchical RBAC policies with caching and deny-overrides-allow."""

    def __init__(
        self,
        graph: RoleGraph | None = None,
        matcher: PatternMatcher | None = None,
        cache: DecisionCache | None = None,
    ) -> None:
        self.graph = graph if graph is not None else RoleGraph()
        self.matcher = matcher if matcher is not None else PatternMatcher()
        self.cache = cache if cache is not None else DecisionCache()

    def add_rule(self, role: str, rule: PolicyRule) -> None:
        self.graph.add_rule(role, rule)
        self.cache.invalidate_roles({role})

    def remove_rule(self, role: str, rule: PolicyRule) -> bool:
        removed = self.graph.remove_rule(role, rule)
        if removed:
            self.cache.invalidate_roles({role})
        return removed

    def attach_parent(self, child_role: str, parent_role: str) -> None:
        self.graph.attach_parent(child_role, parent_role)
        self.cache.invalidate_roles({child_role})

    def detach_parent(self, child_role: str, parent_role: str) -> None:
        self.graph.detach_parent(child_role, parent_role)
        self.cache.invalidate_roles({child_role})

    def evaluate(self, role: str, action: str, resource: str) -> Decision:
        cached = self.cache.get(role, action, resource)
        if cached is not None:
            return cached
        effective_roles = self.graph.ancestors(role)
        decision = self._evaluate_roles(effective_roles, action, resource)
        self.cache.put(role, action, resource, decision)
        return decision

    def evaluate_principal(self, roles: list[str], action: str, resource: str) -> Decision:
        """Evaluate across all roles assigned to a principal."""
        matched_allow: Decision | None = None
        for role in roles:
            res = self.evaluate(role, action, resource)
            if not res.allowed and res.matched_rule_id is not None:
                return res
            if res.allowed and matched_allow is None:
                matched_allow = res
        if matched_allow is not None:
            return matched_allow
        return Decision(allowed=False, reason="default deny")

    def _evaluate_roles(self, roles: list[str], action: str, resource: str) -> Decision:
        for role in roles:
            for rule in self.graph.rules_for(role):
                if self.matcher.match_action(rule.action, action) and self.matcher.match_resource(
                    rule.resource_pattern, resource
                ):
                    if rule.effect == "allow":
                        return Decision(
                            allowed=True,
                            reason="explicit allow",
                            matched_role=role,
                            matched_rule_id=rule.rule_id or None,
                        )
                    return Decision(
                        allowed=False,
                        reason="explicit deny",
                        matched_role=role,
                        matched_rule_id=rule.rule_id or None,
                    )
        return Decision(allowed=False, reason="default deny")
