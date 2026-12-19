Repair parser.load(defaults, text, env). Recursively merge JSON objects;
all other values replace, including lists, null and falsey scalars. Neither
input may be mutated or share mutable state with results. Resolve placeholders
in string values throughout the merged tree (including lists), not keys.
${NAME} uses the supplied string environment or empty string. ${NAME:-fallback}
uses fallback if missing or empty; support embedded and nested fallbacks.
Names are uppercase identifiers. Environment values are literal, not templates.
