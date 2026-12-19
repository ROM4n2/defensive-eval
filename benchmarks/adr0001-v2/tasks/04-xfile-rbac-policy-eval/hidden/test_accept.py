import pytest

from evaluator import PolicyEvaluator
from matcher import PatternMatcher
from roles import RoleGraph
from schema import PolicyRule


def test_inherited_deny_overrides_direct_allow():
    ev = PolicyEvaluator()
    ev.add_rule("org-policy", PolicyRule("deny", "delete", "projects/**/secrets", rule_id="org-deny"))
    ev.add_rule("team-lead", PolicyRule("allow", "delete", "projects/alpha/secrets", rule_id="lead-allow"))
    ev.attach_parent("team-lead", "org-policy")
    ev.attach_parent("eng-mgr", "team-lead")

    res = ev.evaluate("eng-mgr", "delete", "projects/alpha/secrets")
    assert res.allowed is False
    assert res.matched_role == "org-policy"
    assert res.matched_rule_id == "org-deny"

    # Also verify across multiple roles assigned to a principal.
    ev.add_rule("breakglass", PolicyRule("allow", "delete", "projects/alpha/secrets", rule_id="bg-allow"))
    principal_res = ev.evaluate_principal(["breakglass", "eng-mgr"], "delete", "projects/alpha/secrets")
    assert principal_res.allowed is False
    assert principal_res.matched_rule_id == "org-deny"


def test_single_vs_multi_segment_resource_globbing():
    m = PatternMatcher()
    assert m.match_resource("projects/*/secrets", "projects/alpha/secrets") is True
    assert m.match_resource("projects/*/secrets", "projects/a/b/secrets") is False
    assert m.match_resource("projects/*/secrets", "projects//secrets") is False

    assert m.match_resource("projects/**/secrets", "projects/secrets") is True
    assert m.match_resource("projects/**/secrets", "projects/a/secrets") is True
    assert m.match_resource("projects/**/secrets", "projects/a/b/secrets") is True
    assert m.match_resource("projects/**/secrets", "projects/a/b/config") is False
    assert m.match_resource("**/secrets", "secrets") is True
    assert m.match_resource("**/secrets", "a/b/secrets") is True
    assert m.match_resource("logs/app-*.log", "logs/app-2025.log") is True
    assert m.match_resource("logs/app-*.log", "logs/sub/app-2025.log") is False


def test_role_cycle_rejected_without_recursion_error():
    g = RoleGraph()
    g.attach_parent("b", "a")
    g.attach_parent("c", "b")
    with pytest.raises(ValueError):
        g.attach_parent("a", "a")
    with pytest.raises(ValueError):
        g.attach_parent("a", "c")
    assert g.parents_of("a") == set()

    # Verify PolicyEvaluator.attach_parent also rejects cycles without corrupting state.
    ev = PolicyEvaluator()
    ev.add_rule("a", PolicyRule("allow", "read", "docs/x", rule_id="allow-x"))
    ev.attach_parent("b", "a")
    ev.attach_parent("c", "b")
    with pytest.raises(ValueError):
        ev.attach_parent("a", "c")
    assert ev.evaluate("c", "read", "docs/x").allowed is True
    assert ev.graph.parents_of("a") == set()


def test_parent_mutation_invalidates_descendant_cache():
    ev = PolicyEvaluator()
    ev.add_rule("base", PolicyRule("allow", "read", "docs/public", rule_id="allow-read"))
    ev.attach_parent("mid", "base")
    ev.attach_parent("leaf", "mid")

    assert ev.evaluate("leaf", "read", "docs/public").allowed is True
    assert ev.evaluate("mid", "read", "docs/public").allowed is True

    # Adding explicit deny on ancestor must invalidate mid & leaf cache entries.
    ev.add_rule("base", PolicyRule("deny", "read", "docs/public", rule_id="deny-read"))
    assert ev.evaluate("mid", "read", "docs/public").allowed is False
    assert ev.evaluate("leaf", "read", "docs/public").allowed is False

    # Detaching ancestor also invalidates cached allow for descendants.
    ev2 = PolicyEvaluator()
    ev2.add_rule("parent", PolicyRule("allow", "read", "docs/x", rule_id="p-allow"))
    ev2.attach_parent("child", "parent")
    ev2.attach_parent("grandchild", "child")
    assert ev2.evaluate("grandchild", "read", "docs/x").allowed is True
    ev2.detach_parent("child", "parent")
    assert ev2.evaluate("grandchild", "read", "docs/x").allowed is False
