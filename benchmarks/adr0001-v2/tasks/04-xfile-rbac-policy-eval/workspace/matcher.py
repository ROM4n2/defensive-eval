from __future__ import annotations

import re


class PatternMatcher:
    """Matches action names and slash-delimited resource paths against glob patterns."""

    def __init__(self) -> None:
        self._compiled: dict[str, re.Pattern[str]] = {}

    def match_action(self, pattern: str, action: str) -> bool:
        if pattern == "*":
            return True
        return pattern == action

    def _compile_resource(self, pattern: str) -> re.Pattern[str]:
        if pattern in self._compiled:
            return self._compiled[pattern]
        escaped = re.escape(pattern)
        regex_str = "^" + escaped.replace(r"\*\*", ".*").replace(r"\*", ".*") + "$"
        compiled = re.compile(regex_str)
        self._compiled[pattern] = compiled
        return compiled

    def match_resource(self, pattern: str, resource: str) -> bool:
        return self._compile_resource(pattern).match(resource) is not None
