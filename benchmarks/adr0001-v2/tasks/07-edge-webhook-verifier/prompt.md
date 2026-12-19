A security review identified five hardening gaps in `WebhookReceiver` and its
supporting modules:

1. Signatures are checked against re-serialized canonical JSON instead of the
   exact untouched `raw_body` bytes received on the wire.
2. Signature comparison does not use constant-time `hmac.compare_digest`, and
   `verify_any_signature` only checks the first active secret and first `v1`
   signature (breaking dual-key rotation).
3. Duplicate `t=` timestamps inside `X-Webhook-Signature` are silently
   overwritten instead of being rejected with `SignatureError`.
4. Timestamp validation rejects old timestamps but accepts timestamps arbitrarily
   far in the future.
5. `ReplayGuard` ignores `endpoint` scoping (causing cross-endpoint collisions),
   never evicts expired entries, and does not enforce `max_entries` capacity.

Repair the webhook verifier without breaking existing public APIs.

Required invariants:
- Verify HMAC-SHA256 over `f"{timestamp}.".encode("ascii") + raw_body` using the
  exact untouched `raw_body` bytes (do not re-serialize JSON before verifying).
- `crypto.verify_signature` must use `hmac.compare_digest`, and
  `crypto.verify_any_signature` must accept if ANY active secret matches ANY
  `v1` candidate signature (always using `hmac.compare_digest`).
- `headers.parse_signature_header` must reject duplicate `t=` fields with
  `SignatureError`.
- Timestamp validation must reject any timestamp where
  `abs(now - timestamp) > tolerance_seconds` with `TimestampError`.
- `ReplayGuard.check_and_record(endpoint, delivery_id, now)` must:
  - Evict expired entries (`recorded_at <= now - ttl_seconds`) first.
  - Scope deduplication keys by `(endpoint, delivery_id)` so the same delivery
    ID on two different endpoints does not collide.
  - Return `False` on duplicate live `(endpoint, delivery_id)` (and `True` on
    fresh or expired-then-replayed keys).
  - Enforce `max_entries`: after evicting expired entries, if still at
    capacity, evict the oldest recorded entry before inserting the new one.
