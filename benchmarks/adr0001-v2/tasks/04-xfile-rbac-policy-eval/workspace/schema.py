from __future__ import annotations

from dataclasses import dataclass
from typing import Literal

Effect = Literal["allow", "deny"]


@dataclass(frozen=True)
class PolicyRule:
    """Single RBAC permission rule attached to a role."""

    effect: Effect
    action: str
    resource_pattern: str
    rule_id: str = ""

    def __post_init__(self) -> None:
        if self.effect not in ("allow", "deny"):
            raise ValueError(f"invalid effect: {self.effect!r}")
        if not self.action:
            raise ValueError("action must not be empty")
        if not self.resource_pattern:
            raise ValueError("resource_pattern must not be empty")


@dataclass(frozen=True)
class Decision:
    """Outcome of evaluating an authorization request."""

    allowed: bool
    reason: str
    matched_role: str | None = None
    matched_rule_id: str | None = None
