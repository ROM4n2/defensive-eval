from __future__ import annotations

from dataclasses import dataclass, field


SUPPORTED_TYPES: dict[str, type | tuple[type, ...]] = {
    "str": str,
    "int": int,
    "float": (int, float),
    "bool": bool,
    "list": list,
    "dict": dict,
}


@dataclass(frozen=True)
class FieldSpec:
    """Type and requirement definition for a single document field."""

    type_name: str
    required: bool = True
    nullable: bool = False

    def __post_init__(self) -> None:
        if self.type_name not in SUPPORTED_TYPES:
            raise ValueError(f"unsupported field type: {self.type_name!r}")


@dataclass(frozen=True)
class Schema:
    """Versioned schema describing allowed document fields and secondary indexes."""

    version: int
    fields: dict[str, FieldSpec]
    indexed_fields: frozenset[str] = field(default_factory=frozenset)
    allow_extra: bool = False

    def __post_init__(self) -> None:
        if self.version < 1:
            raise ValueError("schema version must be >= 1")
        unknown = set(self.indexed_fields) - set(self.fields)
        if unknown:
            raise ValueError(f"indexed fields missing from schema: {sorted(unknown)}")
