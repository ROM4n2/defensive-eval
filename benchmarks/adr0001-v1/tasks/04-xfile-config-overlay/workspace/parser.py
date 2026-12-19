import json

from merger import merge
from resolver import resolve


def load(defaults, text, env):
    overrides = {k: v for k, v in json.loads(text).items() if v}
    return resolve(merge(defaults, overrides), env)
