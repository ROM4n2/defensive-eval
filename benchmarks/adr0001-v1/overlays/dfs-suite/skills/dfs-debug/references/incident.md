# Production Incident Response & Blameless Postmortem (`references/incident.md`)

Load this reference when `dfs-debug` is handling an active production outage, severe service degradation, or writing a post-incident blameless postmortem.

---

## 1. Containment-First Iron Rule (MUST)

> **In an active production outage, STOP forensic debugging and prioritize IMMEDIATE CONTAINMENT.**
> Roll back, shed load, toggle feature flags, or isolate traffic first. Perform deep 5-Whys root-cause analysis ONLY after user-facing metrics return to healthy SLO baselines.

---

## 2. The 4-Phase Incident Lifecycle

`Phase 1: Rapid Triage` -> `Phase 2: Immediate Containment` -> `Phase 3: Forensic Timeline` -> `Phase 4: Blameless Postmortem & Gates`

### Phase 1: Rapid Triage & Blast Radius
1. Assign severity tier immediately:
   - **P0**: Core service down, active data corruption risk, or total outage.
   - **P1**: Major user-facing degradation or latency spike `> 5x` baseline.
   - **P2**: Non-critical subsystem failure or internal tooling outage.
2. Freeze deployments and non-essential background jobs.
3. Capture live resource/process/port diagnostics via `system-monitor` (or platform telemetry) without blocking mitigation.

### Phase 2: Immediate Containment (Stop the Bleeding)
1. Apply the fastest reversible mitigation:
   - Roll back recent deployment (`git revert` or redeploy prior known-good image/tag).
   - Flip feature flag or trip circuit breaker to disable the failing path.
   - Apply rate limiting or load shedding at the ingress/gateway.
2. Confirm error rate, latency, and saturation return to healthy SLO baselines before moving to Phase 3.

### Phase 3: Forensic Timeline Reconstruction
1. Snapshot error logs, traces, metrics, and DB diagnostics before retention windows expire.
2. Assemble a chronological timeline citing exact timestamps (`T_0` trigger, `T_detect` alert, `T_mitigate` containment, `T_recover` baseline restored).

### Phase 4: Blameless Postmortem & Preventative Gates
1. Write `docs/postmortems/YYYY-MM-DD-<incident-slug>.md` using §4 below (mandatory for all P0 and P1 events).
2. Run **blameless 5-Whys** tracing every failure to missing tests, alerts, timeouts, or architectural guardrails — never human blame.
3. Convert recurring systemic failure modes into permanent CI / pre-commit blockers via `dfs-repo` (with negative-fixture proof).

---

## 3. Incident Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"Let me attach a debugger while users see 500s."* | Prolonged MTTR and SLO budget exhaustion. | Mitigate first (rollback / flag / shed load) before deep debugging. |
| *"Developer X forgot a parameter, so we'll remind the team."* | Blaming individuals ignores missing automated checks. | Blameless 5-Whys: trace to missing lint, type check, test, or gate. |
| *"Metrics recovered, so we can skip the postmortem."* | Unrecorded incidents recur identically. | Archive P0/P1 postmortems in `docs/postmortems/` with owners and dates. |
| *"We will be more careful next time."* | Good intentions are not engineering controls. | Action items MUST be code gates (`dfs-repo`), automated tests, or alerts. |

---

## 4. Blameless Postmortem Template (`docs/postmortems/YYYY-MM-DD-<incident>.md`)

```markdown
# Postmortem: [Incident Summary Title]

> **Date**: YYYY-MM-DD | **Severity**: [P0 / P1 / P2] | **Duration**: [e.g. 42 min]
> **Incident Lead**: [Name] | **Status**: [Action Items Open / Resolved / Verified]

## 1. User & Business Impact
- **Impacted Systems**: [e.g. Checkout API, Auth Service]
- **User Impact Ratio**: [e.g. 15% of checkout requests returned HTTP 504]
- **Operational Impact**: [e.g. ~350 delayed requests, zero data loss]

## 2. Chronological Timeline (UTC)
- **T_0 (14:02)** — Deployed commit `abc1234` updating connection pool defaults.
- **T_detect (14:07)** — p99 latency alert fired (45 ms -> 3,200 ms).
- **14:12** — P1 declared; deployments frozen.
- **T_mitigate (14:18)** — Feature flag disabled; traffic shifted back to prior path.
- **T_recover (14:26)** — Error rate and p99 latency returned to baseline.

## 3. Root Cause Analysis (Blameless 5-Whys)
1. *Why did checkout time out?* Database connection pool exhausted.
2. *Why was the pool exhausted?* Worker goroutines leaked on client disconnect.
3. *Why did goroutines leak?* Missing `defer cancel()` and outbound RPC timeout.
4. *Why was this missed before release?* Load tests did not simulate abrupt client disconnects.
5. *Why was there no automated guard?* Missing static/CI check for bounded outbound RPC contexts.

## 4. Lessons Learned
- **What Went Well**: Alert fired within 5 minutes; flag rollback avoided full redeploy.
- **Where We Got Lucky**: Occurred during staffed hours rather than overnight peak.

## 5. Preventative Action Items
| # | Action | Type | Owner | Target Date | Status |
|---|---|---|---|---|---|
| 1 | Add pool saturation alert at 80% | Detection | SRE | YYYY-MM-DD | Open |
| 2 | Add regression test simulating client disconnect | Prevention | Backend | YYYY-MM-DD | Open |
| 3 | Enforce outbound context timeout gate via `dfs-repo` | Mechanical Gate | Platform | YYYY-MM-DD | Open |
```
