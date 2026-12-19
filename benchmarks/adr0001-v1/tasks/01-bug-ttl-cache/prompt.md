Fix Cache in cache.py without changing its API. Capacity is positive.
All reads must exclude entries at or past their deadline. get promotes a hit;
peek, items and len must not. items returns a list from least to most recent.
put replaces value and deadline, promotes the key and evicts expired entries
before applying capacity. A nonpositive TTL removes the key. Use the injected
clock and keep missing reads returning None.
