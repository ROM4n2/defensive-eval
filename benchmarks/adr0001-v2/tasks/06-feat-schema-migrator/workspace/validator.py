from __future__ import annotations

from typing import Any

from schema import FieldSpec, SUPPORTED_TYPES, Schema


class ValidationError(ValueError):
    """Raised when a document violates its target Schema."""


def _matches_type(value: Any, spec: FieldSpec) -> bool:
    if value is None:
        return spec.nullable
    if spec.type_name == "int":
        return type(value) is int
    if spec.type_name == "float":
        return isinstance(value, (int, float)) and not isinstance(value, bool)
    return isinstance(value, SUPPORTED_TYPES[spec.type_name])


def validate_document(doc: dict[str, Any], schema: Schema) -> list[str]:
    """Return a list of schema validation error messages (empty if valid)."""
    errors: list[str] = []
    if not isinstance(doc, dict):
        return ["document must be a dict"]
    for name, spec in schema.fields.items():
        if name not in doc:
            if spec.required:
                errors.append(f"missing required field: {name}")
            continue
        if not _matches_type(doc[name], spec):
            errors.append(f"field {name!r} expected {spec.type_name}")
    if not schema.allow_extra:
        extras = sorted(set(doc) - set(schema.fields))
        if extras:
            errors.append(f"unexpected fields: {extras}")
    return errors


def require_valid(doc: dict[str, Any], schema: Schema, key: str = "") -> None:
    errors = validate_document(doc, schema)
    if errors:
        prefix = f"{key}: " if key else ""
        raise ValidationError(prefix + "; ".join(errors))
