Extend limiter.Limiter, keeping allow(key) equivalent to acquire(key, 1).
Add acquire(key, tokens=1) returning bool, non-consuming retry_after(key,
tokens=1) returning seconds until available (zero if ready), and reset(key)
restoring only that key to full capacity. Both weighted methods reject
non-integers (including bool) and values outside 1..capacity with ValueError.
Use positive integer capacity, positive refill rate in tokens/second and
the injected monotonic clock. Preserve fractional credit, independent keys
and thread safety. A rejected acquisition spends nothing.
