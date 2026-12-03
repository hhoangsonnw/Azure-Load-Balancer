# ADR-11: shared passive failure detection and temporary ejection

**Status:** approved (OQ-49, EV-77, as of commit d7561e1; the error rules of OQ-46, EV-120), except
what names OQ-47, which stays proposed; what names OQ-51 and the OQ-14 limits were approved (EV-146). Direction approved (EV-59); owner decisions of EV-64,
EV-67 and EV-70 applied.
Implemented: §13 (PB-53), §2 to §7 (PB-48,
EV-108), §8 except its detection and exclusion times, and §14 (PB-49, EV-147); §9 by PB-20 and PB-22
(EV-124, EV-132); §11 is not. Proxy events also carry `seq`, their decision order (EV-147). Background:
`docs/research/2026-11-29-failure-aware-routing.md`. Pilot plan:
`docs/research/2026-11-29-pb50-pilot-plan.md`.

Marks: **[O]** owner decision (EV-59, EV-64, EV-67 or EV-70). **[P]** engineering proposal: approved
with OQ-49 (EV-77) unless it names OQ-47, which is open, or OQ-46 or OQ-51, approved later (EV-120, EV-146). **[D]** deliberately deferred. **[V]** measured in a scratch
experiment (EV-65, EV-68, EV-71, EV-73, EV-74). §10 lists decisions, proposals, deferrals and limitations.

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

Outcome classification (§5) belongs to the proxy, not to this component: one classification, handed
unchanged to every consumer. [O] Passive health is one consumer; HALB's error term (§9, PB-20) is
the other. It runs when a consumer exists; with none, no outcome is recorded. [P]

```json
"passive_health": { "consecutive_failures": <int ≥ 1>, "cooldown_ms": <int > 0>, "max_ejected": <int ≥ 1> }
```

All three are required when the block is present, and loading fails otherwise; there are no
defaults, because the values come from pilots. There is no field for the number of probes. [P] The
block is part of `config_hash`. Primary formal evaluation runs have it on, with identical settings
for every applicable policy. [O]

## 3. State machine [O], details [P]

```text
            failures reach the threshold and a slot is free
  CLOSED ───────────────────────────────────────────────▶ OPEN
     ▲                                                      │ cooldown elapsed (checked at selection)
     │ probe succeeds                                       ▼
     └──────────────────────────────────────────────── HALF-OPEN
                  probe fails: back to OPEN, new cooldown of the same length (event: probe_result only, EV-146)
                  probe client, ambiguous or rejected: stay HALF-OPEN, reservation released
```

Per backend: state, failure counter, cooldown end, **generation**, **recovery reservation** (held
by at most one request), waiting-since time. The generation starts at 0 and increases on every move
into OPEN or into CLOSED; OPEN → HALF-OPEN does not change it. One mutex guards the component. Time
comes from the Go clock, so `testing/synctest` can drive it. No background goroutine or timer.

The cooldown is fixed, with no exponential growth. [O]

## 4. Selection and probation

For a mapped, valid request, in one locked step. `R` = backends that are actively ready. `N` = the
backends in `R` that are CLOSED.

1. `R` empty → 503, as today. Passive state is not consulted, and fail-open does not apply. [O]
2. Every OPEN backend whose cooldown has elapsed becomes HALF-OPEN, ready or not. [P]
3. If a HALF-OPEN backend in `R` has no reservation, this request takes it: it is the **designated
   recovery request** (probe) and goes to that backend. The policy is not called, so a policy cannot
   starve recovery. With several such backends, the **longest-waiting** one is taken. [O] Waiting
   starts at the later of the cooldown end and the last release of its reservation without a
   decision; ties go in configured order. [P]
4. Otherwise, if `N` is not empty, the policy picks from `N` (**normal** request).
5. Otherwise **fail open**: the policy picks from the OPEN backends in `R`; only if there are none,
   from the rest of `R`, which are HALF-OPEN with a reservation held (**fail-open** request). [P]
   Fail-open does not promise success. [O]

The policy runs outside the lock. Each forwarded request receives a ticket: backend, generation read
in the locked step, and kind. A request chosen before an ejection is therefore stale. [P]

**Probation invariant [O]:** at most **one designated recovery request per backend** at a time, and
**only that request resolves** the HALF-OPEN decision. Other requests may be in flight to the same
backend, because they were sent before its ejection or while it was OPEN, or may be routed to it by
fail-open when no normally eligible backend exists. None of them closes or reopens it.

**Reservation [P]:** taken in step 3, released exactly once by the request's deferred call, however
the request ends: reply, backend failure, client cancel, deadline, server timeout, rejection without
upstream contact, or panic.

Consequences: a probe does not advance RR's cursor or P2C's random sequence; smooth weighted RR
starts a fresh cycle whenever the set it is given changes (EV-53); a successful probe or fail-open
reply is an ordinary successful reply, so `lrt` observes it.

## 5. Outcomes: at most one terminal outcome per forwarded request [O]

**Upstream contact** means the transport began obtaining a connection for the request
(`httptrace` `GetConn`). [P] [V] Anything that ends before contact is a proxy rejection.

| Class | Cases | Passive health | Error term |
|---|---|---|---|
| Success | 2xx or 3xx, whole body copied, client not cancelled | resets the counter; closes a probe | sample 0 |
| Backend failure | status ≥ 500; connect error; response-header timeout; connection closed or reset before headers; malformed reply; upstream body read failure not caused by the client; a forwarding-deadline expiry attributed to the backend (§13) | counts; reopens a probe | sample 1 |
| Client | client cancel or disconnect; a request-body read error other than a timeout; downstream write error or server write timeout; upstream 4xx; a deadline expiry attributed to the client (§13) | neutral; releases a probe | not sampled |
| Proxy rejection (no outcome) | 404, 400, 413, 503 before selection; anything without upstream contact, such as `CONNECT /light` or a non-ASCII `Upgrade` token (both 502 today) [V], or a transport header check | none; releases a reservation | not sampled |
| Ambiguous | server read timeout on the request body; refused 101 upgrade; any other deadline expiry; everything not listed | neutral; releases a probe | not sampled |

Which rows are decided: connect errors, backend timeouts, upstream 5xx and attributable upstream
body-read failures are failures; complete 2xx and 3xx replies are successes; 4xx, client cancel,
client body errors and ambiguous cases are neutral; rejected requests give no outcome. [O] Every
other detail of the table, including the refused 101, the server read timeout, write errors and the
split between client and ambiguous, is [P].

A response-header timeout is a backend failure. Go starts that timer only after the whole request has
been written and flushed [V], so it follows a completed transmission. [O] A completed transmission
does **not** show that the backend application read the data. [O]

A backend that stops reading an upload is never classed as a client failure on that evidence; where
attribution is not reliable the result is ambiguous. [O] A server read timeout is ambiguous because
the proxy cannot see exactly when that timer expired, so it cannot tell a slow client from a read
attempted late behind a slow backend. [P] `CONNECT /light` is a required regression test: its 502
must not change any backend's state. [O]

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
fully read, and whether a client read, an upstream read or a downstream write is in progress. A
request without a body counts as fully read. Both bodies and the response writer are wrapped.
`context.Canceled` is never a backend failure on its own. Today's log line that blames the backend
for client-caused errors is corrected in the same item.

Failure observations go only to the consumers of §2, each with its own state. `lrt` keeps reading
successful latency only. [O]

## 6. Applying outcomes [O: only the probe resolves; P: the table]

Under the lock. The first matching row applies.

| Ticket | Success | Backend failure | Client or ambiguous | No upstream contact |
|---|---|---|---|---|
| generation differs from current | ignored, recorded | ignored, recorded | ignored | ignored |
| fail-open | no state change, recorded | no state change, recorded | nothing | nothing |
| normal | counter = 0 | counter + 1, never above the threshold; at the threshold, try to eject | nothing: no increment, no reset | nothing |
| probe | CLOSED, counter = 0, reservation released | OPEN, new cooldown, reservation released | reservation released, stays HALF-OPEN, waiting restarts | same, recorded as rejected |

- A normal ticket of the current generation always finds its backend CLOSED. A probe ticket is never
  stale, because only the probe moves a HALF-OPEN backend.
- **Consecutive** means the order in which outcomes are applied under the lock.
- **Simultaneous threshold crossings:** the first ejects and raises the generation; the rest are
  stale.
- **Requests finishing after a transition:** stale, so an old success cannot close the breaker and an
  old failure cannot reopen or extend it.
- **Competing probes:** taking the reservation is one locked step; only one request wins.
- **Cancelled or hung probe:** the handler ends by cancel, deadline or server timeout, and the
  deferred call releases or applies it.

## 7. Ejection cap, fail-open, active changes

- A backend moves CLOSED → OPEN only if the number of backends that are OPEN or HALF-OPEN is below
  `max_ejected` (1 in the three-backend lab [O]). Otherwise it stays CLOSED, the counter stays at the
  threshold and the next failure tries again. Every blocked attempt is recorded. [O]
- The count **includes** ejected backends that are also not actively ready, and they keep their
  passive state. [O] See L-1.
- A change of active readiness changes no passive state. [O]
- Not ready during probation: the backend cannot be chosen and no new reservation is taken; the probe
  already in flight still applies its outcome. [P]
- All backends failing: at most `max_ejected` leave; the rest keep receiving traffic and failing.
  With a cap of 1 and three ready backends `N` never empties, so fail-open does not occur.
- All backends actively not ready: 503. [O]
- One ready backend, OPEN: fail-open sends it traffic. After the cooldown one request is the probe
  and the others remain fail-open requests.

## 8. Evidence: a separate event file per run [O], format [P]

The proxy writes one JSON line per event to its log: `ejected`, `ejection_blocked`, `half_open`,
`probe_start`, `probe_result` (class or `rejected`), `closed`, `streak_reset` (a success ended a run
of failures; carries its length), `outcome_ignored` (stale or fail-open), `fail_open_start`,
`fail_open_end`, and, with or without passive health, `readiness_changed`, written when the registry
eligibility changes and stamped with that moment. `ejected` carries the length of the failure run.
Fields: UTC time, milliseconds since proxy start, backend, generation, outcome class and cause.

- A `half_open` line also carries the time the cooldown ended, because the state changes only at the
  next selection.
- A **fail-open interval** starts at the first selection that routes a request by step 5 of §4, and
  ends at the first later selection that finds `N` not empty or `R` empty (cause: none ready). A
  selection that only takes a reservation neither starts nor ends one.
- Every run with a worker workload fault ends with that fault deactivated, after `run_end` where the
  scenario has no earlier switch-off, so each activation has a `fault_cleared` line with its counts.
  A stopped worker has neither. [P]
- The run tooling adds `run_start`, `run_end`, `fault_injected` and `fault_cleared`. A fault line's
  time is the UTC time at which the worker logged receiving the activation or deactivation signal
  (§14), or, for a stopped worker, the E07 origin below. It also carries the requested (scheduled)
  time and the difference; `fault_cleared` carries
  the requests the worker received and failed while active. A burst that used up its count is logged
  too, but that moment is never used as the recovery start. Fail-open events and fault times are
  approved. [O]
- An open interval ends at `run_end`. Time in each state is derived from these lines. Time to
  ejection is `ejected` minus `fault_injected`; time to return is `closed` minus `fault_cleared`.

Every E05 run records ejection, probation, recovery and fail-open events, also when there are none.
[O] Every run has an event file, with the passive block present or absent; with it absent the file
holds the tooling's lines and `readiness_changed`. [P] The proxy restarts for each run (state reset,
NFR-05), and the run tooling stores the events as `results/raw/<run_id>/events.jsonl`. The main CSV
fields are unchanged.

### Detection and exclusion times (E07)

Three separate measures, in seconds from the **fault origin**. All come from state-change events,
never from request outcomes; the last bad assignment (blueprint "failover") is a different measure
and is never used as an exclusion time. [O]

| Name | Event that ends it | Where | State |
|---|---|---|---|
| `detection_s` (**primary**) | first `readiness_changed` to not ready for that backend, at or after the origin | CSV and event file | primary measure [O] |
| `passive_ejection_s` | first `ejected` for that backend, at or after the origin | event file | recorded separately [O] |
| `effective_exclusion_s` | first moment at or after the origin at which the backend is not ready, or is ejected while no fail-open interval is open | event file | recorded separately [O]; definition [P] |

- **Origin [P]:** the moment the stop is issued. In the local lab, the first Docker `kill` event for
  the stopped worker, on the same clock as the proxy container; Docker's `die` event is later, after
  requests have already failed [V]. On Azure, the time the tooling issues the stop, on the machine
  that runs the proxy.

- The tooling writes the three values in one `detection_summary` line. [P]
- **Representation [P]:** a number, including a measured `0`; `not_applicable` when the run has no
  fault, or the mechanism does not exist in it (`passive_ejection_s` with passive health off);
  `unavailable` when it applies but no qualifying event occurred before `run_end`. A run with missing
  telemetry is invalid (blueprint §07): its CSV still carries `unavailable` in such a field, with
  `run_valid` false and the reason.

## 9. HALB error term and slow start

| Mechanism | Question it answers |
|---|---|
| Passive ejection | May this backend receive normal traffic now? [O] |
| HALB error term `E` | Among the eligible, which is preferable? [O] |

HALB keeps its error EWMA independently of passive ejection; both read the same classification [O],
so `E` works with passive health off. Built and tested in PB-20 (AC-54).

**Error observations [P], approved (OQ-46, EV-120):**

| Case | Rule |
|---|---|
| Samples | Success = 0 and backend failure = 1, from any ticket: normal, probe, fail-open or stale. Nothing else is a sample |
| New backend | No estimate until its first sample, and the first sample sets it (0 or 1); averaging starts with the second. No starting value is assumed |
| Idle | After 10 s without a sample (the window §04 uses for latency) the estimate is discarded: no data again. It is never moved toward zero |
| Scoring without data | If either of the two candidates has no estimate, that choice uses no error term and no degraded multiplier for both |
| Ejected | No normal traffic; the same rules apply. Probe and late samples update it |
| Requests finishing during ejection | Sampled: they are real observations, although passive health ignores them as stale |
| Probe | Sampled like any request; success does not reset the estimate |
| Pool estimate (degraded mode) | One EWMA, factor 0.2, fed by the same samples and set by its first one. An interval without samples neither advances nor resets the on/off counts |
| Error awareness off | Configuration field `halb.error_awareness` (default true), part of `config_hash`. Off: `wE` = 0, the other weights rescaled to sum to 1, degraded mode never on. Passive health unaffected. Rescaling cannot change which of two candidates wins |

No zero-error observation is invented for a backend that was not sampled. [O] Latency idle decay
(AC-22) and the degraded-mode thresholds (AC-24) are unchanged. **This replaces blueprint §04's
"new workers start with conservative defaults" for `E`**: with these rules no default is needed.

Ablation: error awareness on/off × passive ejection on/off. [O]

**Slow start [O]:** HALB ramps a backend over about 30 s with the one PB-22 mechanism when it is
newly added, after an active-readiness recovery and after a successful probe, starting no earlier
than that event. The five baselines, and a latency variant, keep their documented selection. [O] If
two of these apply, the ramp starts at the later one. [P]

## 10. Decisions, proposals, deferrals and limitations

| ID | Issue | State |
|---|---|---|
| U-1 | Ejected, not-ready backend and the cap | decided: it counts (EV-64) |
| U-2 | A stalled reply or hung probe never ends | decided: forwarding deadline, §13 (EV-64, EV-67) |
| U-3 | Classification and probation rules | principles decided (EV-64, EV-67); [P] rules approved (EV-77) |
| U-4 | Error term rules | decided: §9 (EV-120) |
| U-5 | Slow start after probation | decided: HALB only (EV-64) |
| U-6 | Slow start after readiness recovery | decided: HALB only (EV-67) |
| U-7 | Passive health in formal evaluation | decided: on, identical settings (EV-67) |

**Owner decisions** are the lines marked [O]. **Engineering proposals** are the lines marked [P].

**Proposed, approved separately from OQ-49:** error-term rules (OQ-46, approved, EV-120); pilot values
and selection rule (OQ-47); fault signal pair and burst method (OQ-51, approved, EV-146).

**Fault limits (OQ-14, EV-146):** delay at most 5000 ms, error count at most 1000.
**Deliberately deferred [D], no value proposed:**
latency-variant values (OQ-48); whether `lrt` and its variant share one EWMA factor in formal
evaluation (OQ-57).

| ID | Limitation accepted by the owner |
|---|---|
| L-1 | An ejected, not-ready backend can hold the only cap slot for the rest of a run (EV-64, EV-67). A second backend failing while `/readyz` passes is then not ejected, and under `lrt` one failing from the start takes all normal traffic. Passive health does **not** remove every sinkholing scenario in this configuration |
| L-2 | A backend that stops reading an upload is judged by transmission (EV-70). Request sent completely: the response-header timeout makes it a backend failure, although nothing shows whether the application read the data. Not sent completely, and responsibility not established: ambiguous, and it is not ejected for it |
| L-10 | A stalled client upload holds the handler, its in-flight count and any reservation until the server read timeout ends the read, even when the forwarding deadline expired earlier. No other cancellation mechanism is added (EV-70) |

| ID | Limitation accepted with OQ-49 (EV-77) |
|---|---|
| L-3 | A slow client that used most of the deadline: if expiry falls while a reply body is being read from the backend, the backend is blamed, unless a read of the client's unfinished body is also in progress (classed client, except that a status of 500 or higher already received stays a backend failure). Before response headers it is not blamed (L-13) |
| L-4 | A dial failure caused by the proxy host itself counts against the backend |
| L-5 | Outcomes apply when the handler returns, which a slow client can delay up to the server write timeout |
| L-6 | Under concurrency a burst of N worker failures may not be applied as N consecutive ones |
| L-7 | The passive pilot runs `lrt` with the untuned factor 0.2, and PB-52 runs HALB with provisional values before PB-24 calibrates |
| L-8 | linux/amd64 signal behaviour was seen only under emulation on an arm64 host |
| L-9 | The deadline also applies in formal evaluation: a request that would now succeed after more than 15 s of forwarding is cut. Whether that counts against the backend depends on §13; it can be client or ambiguous |
| L-11 | Pilot screening has one repetition, so its PF2 recovery value reflects one draw of the fault length and the screening cut can drop a setting that selection would prefer |
| L-12 | Which side of L-2 a given upload falls on depends on request size and operating system, and can vary between runs: with 1 MiB unread on macOS, one set of 12 runs ended 7 at the header timeout and 5 at the deadline, another all 12 at the deadline (EV-74) |
| L-13 | A backend silent before its headers is not blamed when the deadline expires before the response-header timeout. With the default values (deadline 15 s, response-header timeout 10 s) that needs more than 5 s from the start of forwarding to send the request |
| L-14 | If the backend has sent its response headers and a read of its reply body is in progress when the deadline expires, the backend is blamed even though the upload to it was not finished, unless a read of the client's body is also in progress (classed client, except that a status of 500 or higher already received stays a backend failure). The ambiguous result for an unfinished upload (§13) applies only before response headers |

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

The comparison uses a deterministic starvation test of each design on a test prototype, the number
of new parameters and behaviour with ejection on, before either becomes a policy. A design that
needs values PB-24 calibrates cannot be selected. [P] The variant is
evaluated with the EWMA factor 0.2, and its inclusion does not wait for PB-24. [O] The inclusion
criterion, exploration parameters and evaluation budget are recorded before any formal result is
examined, and PB-51 runs the check. [O] An included variant runs the same formal scenarios as plain
`lrt` and does not replace it; PB-52 then covers it. [O] Pilot plan §9. Names are proposed. [P]

## 12. Out of scope

Exponential backoff, success-rate or latency-outlier detection, per-class passive state, multiple
probes, an admin interface, request retries, persistence of state across restarts, per-route
deadlines, passing the deadline to workers.

## 13. Upstream forwarding deadline (prerequisite, PB-53, NFR-29, AC-51)

- Every forwarded request has one overall forwarding deadline, with or without passive health. The
  initial value is **15 s**, configurable: a provisional engineering default, not a calibrated
  optimum. [O]
- Field `transport.forward_deadline_ms`, part of `config_hash`. It starts just before forwarding,
  after any buffering of a chunked body, and covers obtaining a connection, response headers and the
  response body. [P]
- The existing timeouts stay (EV-36) [O], and **any of them may end a request earlier**.

| Timer | Value | Starts | Can end |
|---|---|---|---|
| Server read header | 5 s | when the server starts reading a request (first request: connection accepted; later: its first bytes) | before forwarding |
| Server read | 10 s | same point | a read of the client's body, only while the server is reading it |
| Server write | 30 s | after the request headers are read | writes of the reply |
| Dial | 1 s | start of a new upstream connection attempt | the wait for a connection |
| Response header | 10 s | after the request, body included, is fully written upstream | the wait for response headers |
| **Forwarding deadline** | 15 s | just before forwarding | any wait on the backend that is still open |
| Server idle, upstream idle connection | 60 s, 30 s | when idle | no active request |

- So a backend silent before its headers, after a request that was written at once, ends at **10 s by
  the response-header timeout**, not at 15 s. The deadline can come first when sending the request
  took long enough. [V]
- A **stalled client upload** keeps the handler until the server read timeout ends the client read (or
  the client disconnects), **whether the deadline is shorter or longer**. An earlier expiry does not
  interrupt that read. [O] [V] This is limitation L-10.
- If the **backend** stops reading an upload, the result depends on whether the proxy could send the
  whole request. When it could, the response-header timeout ends the wait: a backend failure. When it
  could not, the deadline ends it: before response headers, ambiguous unless the client-read row below
  applies (after them, see L-14). [O] [V]
- The configuration is rejected unless `response_header_timeout < deadline` and
  `read_timeout + deadline < write_timeout` (10 < 15; 10 + 15 < 30), so a 502 can still be written
  after an expiry. [P]
- Client view: before response headers, 502, as for other transport errors today; after headers, the
  connection is aborted. [P] [V]

**Deadline and handler lifetime are different guarantees. [O]** The deadline bounds **waiting on the
backend**. It does **not** bound the handler. A download the client does not read ends at the server
write timeout; the upstream request is cancelled at the deadline. [V] The in-flight count and any
reservation are released when the handler returns. In the measured cases it returned when the timer
governing the blocked operation fired (header timeout or deadline for a backend wait, read timeout
for a stalled client upload, write timeout for an unread download); no general upper bound is
proven. [V]

Measured (HTTP/1.1, Go 1.27.4, loopback, shortened values): header timeout 200 ms under a 400 ms
deadline ended at 201 ms; a 500 ms header timeout after a 1 s upload ended at 1.5 s; with an 800 ms
upload and a 1 s deadline the deadline ended it at 1.0 s; stall mid-reply ended at the deadline;
stalled client upload, read 1 s under a 1.5 s deadline, ended at 1.0 s, and with a 300 ms deadline
under a 1.5 s read timeout at 1.5 s; unread download ended at the write timeout. A backend that never
read an upload, header timeout 1 s, deadline 3 s, on macOS and in a linux/arm64 container: 1 KiB
ended at the header timeout on both; 1 MiB did on Linux, while on macOS it fell on either side
(EV-74); 64 MiB ended at the deadline on both. The test limit was raised for the large bodies; the lab limit is
1 MiB.

**Attribution.** An expiry is not automatically a backend failure. [O] The first matching row
applies; a status ≥ 500 already received stays a backend failure (§5). [P]

| At the moment of expiry | Class |
|---|---|
| Client body not fully read, and a read of the client's body that began before the expiry is in progress | Client (upload) |
| No response headers yet, otherwise | Ambiguous |
| An upstream body read that began before the expiry is in progress | Backend failure |
| A downstream write is in progress | Client (download) |
| Anything else, such as a read begun after the expiry | Ambiguous |

So a deadline expiry before response headers never blames the backend [P]; a silent backend is
blamed by the response-header timeout. With the current timers the deadline precedes that timeout
only when sending the request took more than 5 s. The first row is rarely reachable with them, since
the read timeout usually fires first. When the deadline expired first, the class it gave stands over
a later read timeout. A client cancel is a different signal (the client's context), and is never
relabelled as a deadline. `lrt` keeps testing the client's context, and a cut reply is not a latency
sample.

## 14. Worker workload fault (PB-49, AC-46)

- SIGUSR1 and SIGUSR2 keep their readiness behaviour. [O] No HTTP control. [O]
- One of two profiles, chosen at startup: **error** (workload routes return 500) or **slowdown**
  (workload routes wait a configured, fixed delay). `/healthz` and `/readyz` are unaffected.
  Activation and deactivation are distinct, idempotent controls, the same for both profiles. [O]
- Host-run termination behaviour must not change silently. [O]
- A slowdown delay must stay below the response-header timeout and the forwarding deadline, with room
  for normal workload time. [O] Margin: delay plus the no-fault P99 at most half the response-header
  timeout. [P]

**Signal pair, approved under OQ-51 (EV-146).** The named candidates were SIGALRM and SIGHUP. Measured [V]: SIGHUP ends
the process today (exit 129 in a container), so handling it would stop a terminal hang-up from ending
a host-run worker. **Approved: SIGALRM activates, SIGVTALRM deactivates.** Neither does
anything to a Go process without a handler, both are delivered repeatedly with `signal.Notify`, and
SIGHUP, SIGINT and SIGTERM still end the process while they are handled. Seen on darwin/arm64
natively and as PID 1, non-root, in `FROM scratch` containers for linux/arm64 and linux/amd64
(emulated), Docker 29.1.3 `docker kill -s`. SIGURG and SIGPROF are used by the Go runtime and
SIGWINCH is sent by terminals; none is used. Because an older worker ignores both signals, the run
tooling must confirm the worker's log line. The current signal channel holds one signal and must be
enlarged, or signals sent close together can be dropped.

**Worker settings [P]** (the block, its profile and delay: approved, EV-77; `error_count` and the log
lines: OQ-51, and bounds: OQ-14, both approved, EV-146): a worker block `"workload_fault": {"profile":
"error"|"slowdown", "delay_ms": n, "error_count": n}`, omitted meaning `error` with no count;
`error_count` fails the next n workload requests after activation and then stops failing, for bursts (the fault stays active until the clear signal, which carries its counts)
(OQ-51); delay at most 5000 ms, count at most 1000 (OQ-14). The worker logs each activation and
deactivation signal with its UTC receipt time, whether or not it changes anything, a used-up
burst, and the requests received and failed while active; its log has no timestamps today.
