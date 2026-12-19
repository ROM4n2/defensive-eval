"""YAML-style frontmatter parsing shared by handoff rotation/verification and ledger advisories."""
from __future__ import annotations

import re

_FRONTMATTER_RE = re.compile(r"^---\n(.*?)\n---(?:\n|$)", re.S)


def parse_frontmatter(text: str) -> dict[str, str]:
    """Return flat `key: value` pairs from a leading `---` block; empty dict when absent."""
    match = _FRONTMATTER_RE.match((text or "").replace("\r\n", "\n"))
    if not match:
        return {}
    fields: dict[str, str] = {}
    for line in match.group(1).splitlines():
        if ":" not in line:
            continue
        key, value = line.split(":", 1)
        fields[key.strip()] = value.strip().strip('"').strip("'")
    return fields
