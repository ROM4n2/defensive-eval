def merge(base, overrides):
    result = base.copy()
    for key, value in overrides.items():
        if isinstance(value, dict) and isinstance(result.get(key), dict):
            result[key].update(value)
        elif value:
            result[key] = value
    return result
