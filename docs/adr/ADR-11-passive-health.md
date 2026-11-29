# ADR-11: shared passive failure detection and temporary ejection

**Status:** proposed, awaiting the owner's review. Direction approved in EV-59. **Nothing is
implemented.** Background and sources: `docs/research/2026-11-29-failure-aware-routing.md`.
Pilot plan: `docs/research/2026-11-29-pb50-pilot-plan.md`.

Marks used below: **[O]** decided by the owner (EV-59). **[P]** proposed here, needs approval.
**[U]** unresolved, listed in §10.

## 1. Context

Readiness removes a backend only when `/readyz` fails. A backend whose workload requests fail while
`/readyz` passes stays routable, and some policies then favour it (EV-56). This adds one small
component for this testbed. It is not a general circuit-breaking library. No request is retried.

## 2. Two independent health dimensions [O]

| Dimension | Owner | Values | Changed by |
|---|---|---|---|
| Active readiness | health checker (`internal/health`, unchanged) | ready, not ready | `/readyz` probes |
| Passive health | new passive component | CLOSED, OPEN, HALF-OPEN | outcomes of forwarded requests, and time |

Neither writes the other's state. The registry keeps the readiness flag it has today. Effective
eligibility is **computed at selection time** from both. Active exclusion is never overridden.

Configuration block absent: no passive component is created and selection behaves as it does today. [O]

Outcome classification (§5) belongs to the proxy, not to this component. It runs when a consumer
exists: passive health, or a policy that reads outcomes (HALB's `E`, §9). With no consumer nothing
is wrapped. [P]

```json
"passive_health": { "consecutive_failures": <int ≥ 1>, "cooldown_ms": <int > 0>, "max_ejected": <int ≥ 1> }
```

All three are required when the block is present; there are no defaults, because the values come from
pilots. One probation request per backend is the owner's pilot setting [O]; giving it no
configuration field is proposed [P]. The block is part of `config_hash`.

## 3. State machine [O], details [P]

```text
            failures reach the threshold and a slot is free
  CLOSED ───────────────────────────────────────────────▶ OPEN
     ▲                                                      │ cooldown elapsed (checked at selection)
     │ probe succeeds                                       ▼
     └──────────────────────────────────────────────── HALF-OPEN
                          probe fails: back to OPEN, new cooldown
                          probe neutral: stay HALF-OPEN, slot released
```

Per backend: state, failure counter, time it opened, **generation**, probe-in-flight flag. One mutex
guards the component. Time comes from the Go clock, so `testing/synctest` can drive it. No
background goroutine or timer.

The cooldown is fixed, with no exponential growth. [O]

## 4. Selection [P]

For a mapped, valid request:

1. `R` = backends that are actively ready. `R` empty → 503, as today. Passive state is not consulted.
2. Every OPEN backend whose cooldown has elapsed becomes HALF-OPEN.
3. If a HALF-OPEN backend in `R` has no probe in flight, this request **claims the probe** in the same
   locked step and goes to it. The policy is not called, so a policy cannot starve recovery. [O]
   With several such backends, claim the one whose last claim is oldest (never claimed first),
   ties in configured order. [P, U-3]
4. Otherwise the policy picks from `E` = the backends in `R` that are CLOSED.
5. If `E` is empty, **fail open**: the policy picks from all of `R`. Fail-open applies only to passive
   state and does not promise success. [O]

Each forwarded request receives a ticket: backend, generation, kind (normal, probe, fail-open). The
generation is read in the same locked step that computes `E`; the policy runs outside the lock, so a
request chosen before an ejection is stale. [P] Consequences: a probe does not advance RR's cursor or P2C's random sequence; smooth
weighted RR starts a fresh cycle whenever the eligible set changes (EV-53); a successful probe is an
ordinary successful reply, so `lrt` observes it.

While a probe is in flight and no other backend is eligible, further requests go to that backend as
fail-open traffic. They are not probes.

## 5. Outcomes: at most one per forwarded request [O]

Recorded by one deferred call, so it also runs when `ServeHTTP` panics.

| What happened | Outcome |
|---|---|
| Rejected before forwarding: 404, 400, 413, 503 | none |
| `ReverseProxy` rejects the request before the transport's `RoundTrip` runs (CONNECT, non-ASCII `Upgrade` token; both give 502 today) [P] | none; a claimed probe is released |
| Upstream status ≥ 500, even if the client then cancels | failure |
| Connect error, response-header timeout, connection closed or reset before headers, malformed reply | failure |
| Reading the upstream body fails while the client is still connected and the client did not cause it | failure |
| 2xx or 3xx, whole body copied, client not cancelled | success |
| 4xx | neutral |
| Client cancel, client request-body read error, downstream write error, server write timeout | neutral |
| Refused 101 upgrade [P] | neutral |
| Anything ambiguous | neutral |

Precedence [P]: upstream failures are observed at `RoundTrip` (status or error) and at upstream body
reads, never inferred from `ErrorHandler`. The first upstream failure observed while the client's
request context is still live is latched and wins over any later client cancel, client body error or
write error. An error first seen after that context is done is not an upstream failure. Each such
pair is tested.

Attribution needs two facts the proxy does not record today: whether reading the **client's** request
body failed, and whether reading the **upstream** body failed. Both bodies are wrapped. A
`context.Canceled` error is never an upstream failure on its own. Today's log line that blames the
backend for client-caused errors is corrected in the same item.

Failure observations go only to passive health and `E`, each with its own state. `lrt` keeps reading
successful latency only. [O]

## 6. Applying outcomes: concurrency and stale results [P]

The generation increases on every move into OPEN or into CLOSED. Under the lock:

| Ticket and current state | Success | Failure | Neutral |
|---|---|---|---|
| generation differs from current | ignored, counted | ignored, counted | ignored |
| fail-open ticket | ignored for state [P] | ignored for state [P] | ignored |
| normal, CLOSED | counter = 0 | counter + 1, never above the threshold; at the threshold, try to eject | nothing |
| normal, not CLOSED (raced with an ejection) | ignored | ignored | ignored |
| probe, HALF-OPEN | CLOSED, counter = 0 | OPEN, new cooldown | slot released, stays HALF-OPEN |

- **Concurrent completions:** "consecutive" means the order in which outcomes reach the component.
- **Simultaneous threshold crossings:** the first ejects and raises the generation; the rest are stale.
- **Requests finishing after an ejection:** stale, so an old success cannot close the breaker and an
  old failure cannot extend it.
- **Competing probes:** the claim and the flag change happen under one lock; only one wins.
- **Cancelled probe:** neutral; the next request may claim.

## 7. Ejection cap, fail-open, active changes

- A backend moves CLOSED → OPEN only if the number of backends that are OPEN or HALF-OPEN is below
  `max_ejected` (1 in the three-backend lab [O]). Otherwise it stays CLOSED, the counter stays at the
  threshold, the next failure tries again, and the blocked ejection is recorded.
- The count includes ejected backends that are **also** not actively ready. [P, U-1] This never exceeds
  the cap, but such a backend holds the slot while another one fails.
- A change of active readiness changes no passive state. [O]
- Not ready during probation: the backend cannot be chosen and no new probe is claimed; the probe
  already in flight still applies its outcome to passive state. [P]
- A backend that returns to ready keeps its passive state.
- All backends failing: at most `max_ejected` leave; the rest keep receiving traffic and failing.
- All backends actively not ready: 503; passive state is irrelevant until one is ready.
- One ready backend, OPEN: fail-open sends it normal traffic; after the cooldown one request is also
  the probe.

## 8. Evidence: a separate event file per run [O], format [P]

The proxy writes one JSON line per event to its log: `ejected`, `ejection_blocked`, `half_open`,
`probe_start`, `probe_result`, `closed`, `fail_open_start`, `fail_open_end`, plus a running count of
ignored stale outcomes. Fields: UTC time, milliseconds since proxy start, backend, generation,
outcome class and cause. A `half_open` line also carries the time the cooldown ended, because the
state changes only at the next selection. Fail-open is evaluated only at selection: `fail_open_start`
at the first selection that finds `E` empty and `R` not empty; `fail_open_end` at the first later
selection that finds `E` not empty, or `R` empty (cause: none ready). A run that ends in fail-open has
no end line and counts as fail-open until the run ends. The run tooling adds `fault_injected` and
`fault_cleared` lines with UTC times: time to ejection is `ejected` minus `fault_injected`, time to
return is `closed` minus `fault_cleared`. The proxy restarts for each run (state reset, NFR-05), and the run tooling
stores its events as `results/raw/<run_id>/events.jsonl`. The main CSV is unchanged.

## 9. HALB (settle before PB-20) [O]

| Mechanism | Question it answers |
|---|---|
| Passive ejection | May this backend receive normal traffic now? |
| HALB error term `E` | Among the eligible, which is preferable? |

Both read the same outcome classification and each keeps its own state, so `E` works with passive
health off, as the ablation and AC-24 need. [P] `E` also sees fail-open outcomes. [P, U-3] Ablation:
`E` on/off × passive on/off. [O] Open points: U-4.

## 10. Unresolved decisions and risks

| ID | Issue | Options or note |
|---|---|---|
| U-1 | Does an ejected backend that is not ready use the cap slot? | Proposed yes (never exceeds the cap). Alternative: count only ready ones; then two can be ejected after the first recovers readiness |
| U-2 | **A stalled reply has no end.** With no end-to-end deadline (OQ-23), a backend that sends headers and then stalls ends as a client cancel (neutral) and is never ejected; a probe stuck the same way keeps it HALF-OPEN for as long as the client waits | Deadline for probes only; an end-to-end deadline for all requests; or accept. A deadline expiry reaches the proxy as a context error, so it counts only if §5 names it an upstream failure. OQ-23 said to revisit before failure experiments |
| U-3 | The proposed points: refused 101 neutral; fail-open outcomes ignored for state but seen by `E`; probe outcome applied while not ready; `lrt` observing probes; unlimited fail-open requests to a HALF-OPEN backend while its probe is in flight (they are not probes); claim order with several HALF-OPEN backends; failure precedence; no outcome without `RoundTrip` | Approve or change |
| U-4 | HALB: what `E` holds for a backend with no recent outcomes (after ejection it may stay high and starve it); how "E off" redistributes its weight, given weights sum to 1 (AC-21); whether degraded mode (AC-24) is off with it, since ejection also lowers the pool error rate | Needed by PB-20 |
| U-5 | Does HALF-OPEN → CLOSED start the ~30 s slow start that blueprint §04 and AC-25 apply to recovered workers? Without it a recovered backend with no active requests may take a burst under `lr` or HALB | Needed by PB-48 and PB-22 (OQ-52) |
| R-1 | An idle-connection reuse race produces 502s that now count as failures (EV-37) | Keep the proxy idle timeout below the workers'; measure in PF6 |
| R-2 | Telling client-caused from upstream-caused errors relies on Go transport behaviour | Real-server tests for each row of §5 |
| R-3 | With ejection on, the stopped-worker measurement (AC-09) changes | The lab test runs with the block absent |
| R-4 | Ejection does not fix `lrt` starvation (F-C) | Enhanced variant, §11 |

## 11. Enhanced latency baseline (investigate first, then choose) [O]

`lrt` is never changed or replaced.

| | `lrt-explore` | `lrt-decay` |
|---|---|---|
| Idea | When a backend's average for a class is older than an interval, send it one request, at most one in flight | An old average loses weight with age |
| New parameter | interval | decay time and a target value |
| Cost | Deliberately sends requests to slower backends | Decay toward zero makes any stale backend look fast again; decay toward a class reference needs values that PB-24 calibrates later |
| Failing backend | Ejection handles it | Same |

Comparison before implementation: a deterministic starvation test for each design, the number of new
parameters, and behaviour with ejection on. Inclusion criterion for formal evaluation: see the pilot
plan §6.

## 12. Out of scope

Exponential backoff, success-rate or latency-outlier detection, per-class passive state, multiple
probes, an admin interface, request retries, persistence of state across restarts.
