from evaluator import PolicyEvaluator
from schema import PolicyRule


def test_direct_allow_and_default_deny():
    ev = PolicyEvaluator()
    ev.add_rule("reader", PolicyRule("allow", "read", "projects/alpha/docs", rule_id="r1"))
    res = ev.evaluate("reader", "read", "projects/alpha/docs")
    assert res.allowed is True
    assert res.matched_role == "reader"
    denied = ev.evaluate("reader", "write", "projects/alpha/docs")
    assert denied.allowed is False
    assert denied.matched_rule_id is None


def test_single_level_inheritance():
    ev = PolicyEvaluator()
    ev.add_rule("base", PolicyRule("allow", "read", "projects/alpha/info", rule_id="base-read"))
    ev.attach_parent("dev", "base")
    res = ev.evaluate("dev", "read", "projects/alpha/info")
    assert res.allowed is True
    assert res.matched_role == "base"


def test_decision_cache_hit_and_direct_invalidation():
    ev = PolicyEvaluator()
    rule = PolicyRule("allow", "read", "projects/alpha/status", rule_id="r-status")
    ev.add_rule("viewer", rule)
    assert ev.evaluate("viewer", "read", "projects/alpha/status").allowed is True
    assert ev.evaluate("viewer", "read", "projects/alpha/status").allowed is True
    assert ev.cache.hits == 1
    assert ev.remove_rule("viewer", rule) is True
    assert ev.evaluate("viewer", "read", "projects/alpha/status").allowed is False


def test_wildcard_action_matching():
    ev = PolicyEvaluator()
    ev.add_rule("admin", PolicyRule("allow", "*", "projects/alpha/settings", rule_id="adm"))
    assert ev.evaluate("admin", "delete", "projects/alpha/settings").allowed is True
    assert ev.evaluate("admin", "read", "projects/beta/settings").allowed is False
