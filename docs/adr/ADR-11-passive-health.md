# ADR-11: shared passive failure detection and temporary ejection

**Status:** proposed. Direction approved (EV-59); the owner's decisions of EV-64 are applied.
Final approval is open (OQ-49). **Nothing is implemented.** Background and sources:
`docs/research/2026-11-29-failure-aware-routing.md`. Pilot plan:
`docs/research/2026-11-29-pb50-pilot-plan.md`.

Marks: **[O]** decided by the owner (EV-59, EV-64). **[P]** proposed here, approved only with
OQ-49. **[V]** measured in a scratch experiment (EV-65). Open points are listed in §10.

## 1. Context

Readiness removes a backend only when `/readyz` fails. A backend whose workload requests fail while
`/readyz` passes stays routable, and some policies then favour it (EV-56). This adds one small
component for this testbed. It is not a general circuit-breaking library. No request is retried.
It depends on an upstream forwarding deadline (§13), built first (PB-53).

## 2. Two independent health dimensions [O]

| Dimension | Owner | Values | Changed by |
|---|---|---|---|
| Active readiness | health checker (`internal/health`, unchanged) | ready, not ready | `/readyz` probes |
| Passive health | new passive component | CLOSED, OPEN, HALF-OPEN | outcomes of forwarded requests, and time |

Neither writes the other's state. The registry keeps the readiness flag it has today. Effective
eligibility is **computed at selection time** from both. Active exclusion is never overridden.

Configuration block absent: no passive component is created and selection behaves as it does today.
The forwarding deadline (§13) applies either way. [O]

Outcome classification (§5) belongs to the proxy, not to this component. It runs when a consumer
exists: passive health, or a policy that reads outcomes (HALB's error term, §9). With no consumer
no outcome is recorded. [P]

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
                          probe client or ambiguous: stay HALF-OPEN, slot released
```

Per backend: state, failure counter, cooldown end, **generation**, probe-in-flight flag,
waiting-since time. One mutex guards the component. Time comes from the Go clock, so
`testing/synctest` can drive it. No background goroutine or timer in the component.

The cooldown is fixed, with no exponential growth. [O]

## 4. Selection

For a mapped, valid request, in one locked step. `R` = backends that are actively ready. `N` = the
backends in `R` that are CLOSED.

1. `R` empty → 503, as today. Passive state is not consulted, and fail-open does not apply. [O]
2. Every OPEN backend whose cooldown has elapsed becomes HALF-OPEN, ready or not. [P]
3. If a HALF-OPEN backend in `R` has no probe in flight, this request **claims the probe** and goes
   to it. The policy is not called, so a policy cannot starve recovery. With several such backends,
   the **longest-waiting** one is claimed. [O] Waiting starts at the later of the cooldown end and
   the end of its last probe that was client or ambiguous; ties go in configured order. [P]
4. Otherwise, if `N` is not empty, the policy picks from `N` (normal request).
5. Otherwise **fail open**: the policy picks from the OPEN backends in `R`. Only if there are none
   does it pick from `R`, which then holds only HALF-OPEN backends with a probe in flight. [P]
   Fail-open does not promise success. [O]

The policy itself runs outside the lock. Each forwarded request receives a ticket: backend,
generation read in the locked step above, and kind (normal, probe, fail-open). A request chosen
before an ejection is therefore stale. [P]

**Probation invariant:** at most one probe in flight per backend, always. [O]

**The one exception [P]:** a HALF-OPEN backend with a probe in flight also receives fail-open
requests when no ready backend is CLOSED or OPEN. No other path sends it a second request, apart
from requests chosen before its ejection.

A fail-open request is never a probe: it does not claim, release or decide a probe, and it changes
no passive state, counter, generation, cooldown or waiting time. Its outcome is recorded (§8) and is
seen by the error term (§9). [P]

Consequences: a probe does not advance RR's cursor or P2C's random sequence; smooth weighted RR
starts a fresh cycle whenever the set it is given changes (EV-53); a successful probe or fail-open
reply is an ordinary successful reply, so `lrt` observes it.

## 5. Outcomes: at most one terminal outcome per forwarded request [O]

**Upstream contact** means the transport began obtaining a connection for the request
(`httptrace` `GetConn`). [P] [V] Anything that ends before contact is a proxy rejection.

| Class | Cases | Passive health | Error term |
|---|---|---|---|
| Success | 2xx or 3xx, whole body copied, client not cancelled | resets the counter; closes a probe | sample 0 |
| Backend failure | status ≥ 500; connect error; response-header timeout; connection closed or reset before headers; malformed reply; upstream body read failure not caused by the client; forwarding-deadline expiry attributed to the backend (§13) | counts; reopens a probe | sample 1 |
| Client | client cancel; request-body read error; downstream write error or server write timeout; upstream 4xx; deadline expiry during the client's upload or a downstream write | neutral; releases a probe | not sampled |
| Proxy rejection (no outcome) | 404, 400, 413, 503 before selection; anything without upstream contact, such as `CONNECT /light` or a non-ASCII `Upgrade` token (both 502 today) [V], or a transport header check | none; releases a claimed probe | not sampled |
| Ambiguous | refused 101 upgrade; any other deadline expiry; everything not listed | neutral; releases a probe | not sampled |

`CONNECT /light` is a required regression test: its 502 must not change any backend's state. [O]

**Precedence.** The first conclusively established backend failure wins over a later client cancel.
[O] Established means: a status ≥ 500 was received, or an upstream error (from `RoundTrip` after
contact, or from an upstream body read) was observed while the client's request context was still
live and, if the forwarding deadline had expired, §13 attributes it to the backend. A later client
cancel, client body error or write error does not change it. An error first seen after the client
context is done is not a backend failure. Each such pair is tested. [P]

The outcome is applied once, by a deferred call when the handler returns, so it also runs when
`ServeHTTP` panics. [P]

Attribution is observed at `RoundTrip` and at body reads, **never inferred from `ErrorHandler`**. It
needs facts the proxy does not record today: upstream contact, whether the client's request body was
fully read or failed, and whether an upstream read was in progress. Both bodies are wrapped.
`context.Canceled` is never a backend failure on its own. Today's log line that blames the backend
for client-caused errors is corrected in the same item.

Failure observations go only to passive health and the error term, each with its own state. `lrt`
keeps reading successful latency only. [O]

## 6. Applying outcomes: concurrency and stale results [P]

The generation increases on every move into OPEN or into CLOSED. Under the lock:

| Ticket | Success | Backend failure | Client or ambiguous |
|---|---|---|---|
| generation differs from current | ignored, recorded | ignored, recorded | ignored |
| fail-open | no state change, recorded | no state change, recorded | nothing |
| normal | counter = 0 | counter + 1, never above the threshold; at the threshold, try to eject | nothing |
| probe | CLOSED, counter = 0 | OPEN, new cooldown | slot released, stays HALF-OPEN, waiting restarts |

- **Concurrent completions:** "consecutive" means the order in which outcomes reach the component.
- **Simultaneous threshold crossings:** the first ejects and raises the generation; the rest are stale.
- **Requests finishing after an ejection:** stale, so an old success cannot close the breaker and an
  old failure cannot extend it.
- **Competing probes:** the claim and the flag change happen under one lock; only one wins.
- **Hung or cancelled probe:** the handler ends by client cancel, the deadline (§13) or a server
  timeout, and the deferred call releases or applies it.

## 7. Ejection cap, fail-open, active changes

- A backend moves CLOSED → OPEN only if the number of backends that are OPEN or HALF-OPEN is below
  `max_ejected` (1 in the three-backend lab [O]). Otherwise it stays CLOSED, the counter stays at the
  threshold and the next failure tries again. Every blocked attempt is recorded. [O]
- The count **includes** ejected backends that are also not actively ready, and they keep their
  passive state. [O] **Trade-off, accepted:** such a backend occupies a slot, possibly for the rest
  of the run if it never returns, so with a cap of 1 a second backend that fails while `/readyz`
  passes keeps receiving traffic.
- A change of active readiness changes no passive state. [O]
- Not ready during probation: the backend cannot be chosen and no new probe is claimed; the probe
  already in flight still applies its outcome. [P]
- All backends failing: at most `max_ejected` leave; the rest keep receiving traffic and failing.
  With a cap of 1 and three ready backends `N` never empties, so fail-open does not occur.
- All backends actively not ready: 503. [O]
- One ready backend, OPEN: fail-open sends it traffic. After the cooldown one request is the probe
  and the others are fail-open traffic under the exception in §4.

## 8. Evidence: a separate event file per run [O], format [P]

The proxy writes one JSON line per event to its log: `ejected`, `ejection_blocked`, `half_open`,
`probe_start`, `probe_result`, `closed`, `streak_reset` (a success ended a run of failures; carries
its length), `outcome_ignored` (stale or fail-open), `fail_open_start`, `fail_open_end`. Fields: UTC
time, milliseconds since proxy start, backend, generation, outcome class and cause.

- A `half_open` line also carries the time the cooldown ended, because the state changes only at the
  next selection.
- Fail-open means `R` is not empty and `N` is empty. It is evaluated at every selection:
  `fail_open_start` at the first selection that finds it, `fail_open_end` at the first later one
  that does not (including `R` empty, cause: none ready).
- The run tooling adds `run_start`, `run_end`, `fault_injected` and `fault_cleared` (fail-open
  events and fault times approved [O]). Fault times are the UTC times in the worker's log lines that
  report the change, including a self-clearing burst (§14).
- An open interval (state or fail-open) ends at `run_end`. Time in each state is derived from these
  lines. Time to ejection is `ejected` minus `fault_injected`; time to return is `closed` minus
  `fault_cleared`.

The proxy restarts for each run (state reset, NFR-05), and the run tooling stores the events as
`results/raw/<run_id>/events.jsonl`. The main CSV fields are unchanged.

## 9. HALB error term and slow start (settle before PB-20)

| Mechanism | Question it answers |
|---|---|
| Passive ejection | May this backend receive normal traffic now? [O] |
| HALB error term `E` | Among the eligible, which is preferable? [O] |

HALB keeps its error EWMA independently of passive ejection; both read the same classification [O],
so `E` works with passive health off.

**Behaviour of error observations [P], open under OQ-46:**

- Every success (0) and backend failure (1) is a sample, whatever the ticket: normal, probe,
  fail-open or stale. Client, ambiguous and rejected cases are not sampled.
- Ejected: the backend gets no normal traffic. Proposed: after 10 s without a sample its error EWMA
  moves halfway toward the new-worker default every 10 s, the rule §04 already uses for latency.
  Without it a recovered backend can keep losing comparisons and never be sampled again. The
  default itself is **unset** (blueprint: "conservative defaults").
- Probation: the probe is sampled like any request. Success does not reset the EWMA.
- Error awareness off: `wE` = 0, the other weights are rescaled to sum to 1, and degraded mode is
  off. Rescaling cannot change which of two candidates wins, since both use the same class weights.

Ablation: error awareness on/off × passive ejection on/off. [O]

**Slow start after probation [O]:** after a successful probe HALB ramps the backend with the PB-22
mechanism (about 30 s), starting at the probe's success and not earlier. No second mechanism. Every
other policy returns to its ordinary selection and gains no HALB weighting. If a readiness recovery
also applies, the ramp starts at the later of the two. [P] Whether baselines ramp after a
**readiness** recovery is not decided by any document (OQ-53).

## 10. Decisions, limitations and risks

| ID | Issue | State |
|---|---|---|
| U-1 | Ejected, not-ready backend and the cap | decided: it counts (EV-64) |
| U-2 | A stalled reply or hung probe never ends | decided: forwarding deadline, §13 (EV-64) |
| U-3 | Classification and probation rules | principles approved (EV-64); the exact [P] rules await OQ-49 |
| U-4 | Error term while idle or ejected; its default; what "off" means | open, proposal in §9 (OQ-46) |
| U-5 | Slow start after probation | decided: HALB only (EV-64) |
| U-6 | Slow start after readiness recovery for baselines (NFR-13, AC-25 do not name policies) | open (OQ-53) |
| U-7 | Is passive health on in the frozen evaluation configuration? AC-49 implies yes, which also changes what E07 detection measures | open (OQ-54) |

| ID | Limitation | State |
|---|---|---|
| L-1 | An ejected, not-ready backend can hold the only cap slot indefinitely | accepted (EV-64) |
| L-2 | A backend that stalls while the client's upload is still being read is not blamed | proposed |
| L-3 | A slow client that used most of the deadline: if expiry falls in a backend wait, the backend is blamed | proposed |
| L-4 | A dial failure caused by the proxy host itself counts against the backend | proposed |
| L-5 | Outcomes apply when the handler returns, which a slow client can delay up to the server write timeout | proposed |
| L-6 | Under concurrency a burst of N worker failures may not reach the proxy as N consecutive ones | proposed |
| L-7 | The passive pilot runs `lrt` with the untuned factor 0.2, and the all-six check runs HALB with provisional values; PB-24 calibrates later | proposed |
| L-8 | The fault signals were tested on darwin/arm64 and linux/arm64, not linux/amd64 | proposed |

| ID | Risk | Handling |
|---|---|---|
| R-1 | An idle-connection reuse race produces 502s that count as failures (EV-37) | Keep the proxy idle timeout below the workers'; measure in PF6 |
| R-2 | Telling client-caused from backend-caused errors relies on Go transport behaviour | Real-server tests for each row of §5 and §13 |
| R-3 | With ejection on, the stopped-worker measurement (AC-09) changes | The lab test runs with the block absent |
| R-4 | Ejection does not fix `lrt` starvation (F-C) | Enhanced variant, §11 |

## 11. Enhanced latency baseline

`lrt` is never changed or replaced. [O] The variant investigated first is **bounded periodic
remeasurement**, compared with idle decay. [O]

| | `lrt-explore` (candidate) | `lrt-decay` (comparison) |
|---|---|---|
| Idea | When a backend's average for a class is older than an interval, send it one request, at most one in flight | An old average loses weight with age |
| New parameter | interval | decay time and a target value |
| Cost | Deliberately sends requests to slower backends | Decay toward zero makes any stale backend look fast again; decay toward a class reference needs values that PB-24 calibrates later |
| Failing backend | Ejection handles it | Same |

Comparison before implementation: a deterministic starvation test for each design, the number of new
parameters, and behaviour with ejection on. The inclusion criterion, exploration parameters and
evaluation budget are recorded before any formal result is examined, and PB-51 runs the inclusion
check. [O] See pilot plan §9. Names are proposed. [P]

## 12. Out of scope

Exponential backoff, success-rate or latency-outlier detection, per-class passive state, multiple
probes, an admin interface, request retries, persistence of state across restarts, per-route
deadlines, passing the deadline to workers.

## 13. Upstream forwarding deadline (prerequisite, PB-53, NFR-29, AC-51)

- Every forwarded request has a deadline, with or without passive health. [O]
- Default **15 s** as an engineering default [O], configurable as
  `transport.forward_deadline_ms`, part of `config_hash`. [P]
- It starts just before forwarding, after any buffering of a chunked body, and covers obtaining a
  connection, response headers and the response body. [P]
- Existing timeouts stay (EV-36): dial 1 s, response header 10 s, idle connection 30 s; server read
  header 5 s, read 10 s, write 30 s, idle 60 s. [O]
- The configuration is rejected unless `response_header_timeout < deadline` and
  `read_timeout + deadline < write_timeout`. Current values satisfy both (10 < 15, 10 + 15 < 30),
  so a 502 can still be written after an expiry. [P]
- Client view: before response headers, 502, as for other transport errors today; after headers,
  the connection is aborted. [P] [V]

**The actual guarantee [V].** The deadline bounds **waiting on the backend**. It does **not** bound
the handler's lifetime. A stalled client upload ends at the server read timeout (counted from the
start of the request) and a stalled download at the server write timeout (counted from the end of
the request headers). The upstream request is cancelled at the deadline in both cases. The
in-flight count and any probe are released when the handler returns: with the current values, no
later than about the 30 s write timeout.

Measured with a 300 ms deadline, 1 s read timeout and 2 s write timeout (HTTP/1.1, Go 1.27.4,
loopback): stall before headers ended at 301 ms; stall mid-body at 300 ms; stalled upload at
1001 ms, although `RoundTrip` reported "context deadline exceeded"; unread download at 2001 ms.

**Attribution.** An expiry is not automatically a backend failure. [O]

The first matching row applies. A status ≥ 500 already received stays a backend failure (§5).

| At the moment of expiry [P] | Class |
|---|---|
| The client's request body is not fully read | Client (upload) |
| Waiting for response headers | Backend failure |
| An upstream body read that started before the expiry is in progress | Backend failure |
| A downstream write is in progress | Client (download) |
| Anything else, such as a read started after the expiry | Ambiguous |

A client cancel is a different signal (the client's context), and is never relabelled as a deadline.
`lrt` keeps testing the client's context, and a cut reply is not a latency sample. Because the
deadline also applies in formal evaluation, a request slower than 15 s that succeeds today becomes a
failure.

## 14. Worker workload fault (PB-49, AC-46)

- SIGUSR1 and SIGUSR2 keep their readiness behaviour. [O]
- **SIGALRM activates, SIGHUP deactivates** the workload fault; each is idempotent, neither
  toggles. [P] [V] No HTTP control. [O]
- One of two profiles, chosen at startup: **error** (workload routes return 500) or **slowdown**
  (workload routes wait a configured, fixed delay). `/healthz` and `/readyz` are unaffected. [O]
- Proposed worker config [P]: `"workload_fault": {"profile": "error"|"slowdown", "delay_ms": n,
  "error_count": n}`; omitted means `error` with no count. `delay_ms` is required for `slowdown` and
  its value is unset (bounds: OQ-14). With `error_count`, activation fails the next n workload
  requests and then clears itself, which produces exact bursts; activating during a burst changes
  nothing.
- Each change is logged with its UTC time (the worker's log has no timestamps today).

Signal check (EV-65): with `signal.Notify`, SIGALRM and SIGHUP were delivered, repeatedly, to a Go
1.27.4 process natively on darwin/arm64 and as PID 1, non-root, in a `FROM scratch` linux/arm64
container (`docker kill -s`). Without a handler SIGHUP ends the process (exit 129) and SIGALRM does
nothing, so the tooling must confirm the log line after sending a signal. A SIGHUP ignored at start
(`nohup`) is delivered once notified, so a terminal hang-up no longer stops such a worker. SIGURG and
SIGPROF are used by the Go runtime and SIGWINCH is sent by terminals; none is used. The current
signal channel holds one signal and must be enlarged, or signals sent close together can be dropped.
