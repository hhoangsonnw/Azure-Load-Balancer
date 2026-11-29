# Failure-aware routing: findings, prior work and proposal

Date: 2026-11-29. Related: PB-15, PB-48, AC-15, AC-43, OQ-42, EV-55 to EV-57.
**Status: proposal. Nothing here is implemented.** The owner chose to finish PB-15 as built, temporarily
(EV-55), and does not accept these limitations as permanent.

**Superseded in part (EV-59):** the design is now `docs/adr/ADR-11-passive-health.md` and the pilot is
`docs/research/2026-11-29-pb50-pilot-plan.md`. Sections 3 to 7 below are the first proposal; sections
1, 2 and the sources remain the record of findings and prior work.

## 1. Findings

`lrt` is built to its approved contract (EV-54): only successful replies are measured, a backend with
no sample counts as fastest, and there is no idle decay. Three failures follow.

| ID | Finding | Reproduction | Observed |
|---|---|---|---|
| F-A | **Cold-start failure.** A backend that never succeeds is never sampled, so it stays "fastest" | `TestLRTLimitationBrokenBackend`: one good and one always-500 backend, 30 sequential GET | 1 × 200, 29 × 500; broken backend has no sample |
| F-B | **Stale successful latency.** A fast backend that starts failing keeps its old average | `TestLRTLimitationStaleSuccess`: averages seeded, A then only fails, 30 requests | 30 × 500, all to A; A stays at 10 ms; healthy B gets 0 |
| F-C | **Healthy-backend starvation.** A backend that once looked slower is not measured again | `TestLRTLimitationStarvation` (synthetic latencies), and the PB-15 Compose lab | B picked 0 of 30 although its modelled latency fell to 1 ms. Lab: 30 sequential requests split 0 / 0 / 30 |

Provenance: F-A was first observed by the PB-15 reviewer with a temporary test (200 × 1, 500 × 29);
that file was not retained, and the committed test reproduces the same counts. The reviewer stated F-B
from reading the code; it is reproduced for the first time here. F-C was observed by QA in the lab.
The tests are in `internal/router/lrt_limitations_test.go` (commit 676917e) and assert **current**
behaviour: a change that fixes a finding must change its test on purpose.

Readiness checks remove a backend only if `/readyz` also fails (2 failures, 2 s apart). A backend
whose requests fail while `/readyz` passes is never removed. No current lab fault mode produces that
state: SIGUSR1 fails readiness.

Related limits, from the same review: 4xx replies are samples; a sample can be recorded if the client
disconnects after the copy but before the server's final flush; per-request observation overhead is
not measured; client-caused errors are still logged against the backend as 502 (known since PB-09).

## 2. What other systems do

Values are each project's documented defaults, listed for reference. **None is adopted here.**

| System | Failing backend | Cold or stale backend | Documented defaults |
|---|---|---|---|
| Envoy outlier detection [1][2] | Passive ejection from the eligible set; ejection time grows with repeats; cap on ejected share; panic threshold | Returns automatically after the ejection time; a passing active health check un-ejects by default | consecutive 5xx 5; interval 10 s; base ejection 30 s; max 300 s; max ejected 10%; panic threshold 50% [3] |
| NGINX passive checks [4][5] | `max_fails` failures within `fail_timeout` marks it unavailable for `fail_timeout`; connection errors and timeouts always count, 5xx only if listed, 403/404 never | Tried again with live traffic after the period; `slow_start` and `least_time` are commercial features | `max_fails` 1; `fail_timeout` 10 s |
| Finagle failure accrual [6][7] | Endpoint marked dead on consecutive failures or low success rate; fails open | One probe request on return; it must succeed | 5 consecutive, or success below 80% over 30 s (min 5 requests); jittered exponential backoff 5–300 s |
| Finagle Peak EWMA [8] | **Does not handle failures itself**: a failed attempt's duration is recorded like a success | Cost decays with time, so a stale slow endpoint is tried again; an unmeasured endpoint with a request in flight is heavily penalised | decay time is set by the user |
| Linkerd [9][10] | Opt-in failure accrual; probation with a single probe; optional latency penalty for failures | Probe after backoff | 7 consecutive; penalty 1 s to 60 s; jitter 0.5; optional failure latency penalty 5 s |
| Google SRE book [11] | Names the problem "sinkholing" for least-loaded routing; fix: count recent errors as active requests | — | — |
| Prequal [12] | Names sinkholing; uses heuristics but omits their details | Probe results expire by age | — |
| L3 (research) [13] | Success rate is an input to weights | Without samples, averages decay toward their initial values; low-weight backends keep a minimum share | half-life 5 s (latency) |

**Limits of this evidence.** The vendor defaults are tuned for large fleets; with 3 backends a 10%
ejection cap or a request-volume minimum behaves very differently. I found no controlled study that
sets these values at this scale, and no source that directly tests a shared ejection layer for a fair
policy comparison. Perplexity's deep research was unavailable (HTTP 403, needs paid credits); search
results and primary pages were used.

## 3. Shared mechanism, or `lrt` only?

| Policy | Exposure to a failing but "ready" backend (reasoning from the code, only `lrt` reproduced) |
|---|---|
| `rr`, `wrr` | Keep sending their fixed share |
| `lr`, `p2c` | A fast failure leaves few requests in flight, so under concurrency it attracts more (sinkholing) |
| `lrt` | Worst case: F-A and F-B |
| HALB (planned) | Has an error term and a degraded mode (blueprint §04, AC-24), plus idle decay (AC-22) |

**Recommendation: shared.** Put passive ejection in the eligibility step, beneath all six policies.

- The blueprint already requires that all policies share health eligibility and connection settings.
- Without it, HALB would be the only policy with failure awareness, and failure scenarios would favour
  it for a reason unrelated to its scoring.
- Policy definitions stay unchanged, so `lrt` remains the plain baseline.

Risks to handle: HALB would see failures twice (its error term and ejection), which can hide what the
term contributes (RQ2), so run the ablation with the mechanism on and off; ejecting every backend must
be impossible; H1 (E05, unequal capacity, no injected failures) stays unaffected only if the mechanism
never triggers there, which has to be verified and reported per run.

**Starvation (F-C) is not solved by ejection.** It is specific to latency memory. HALB has idle decay;
`lrt` has nothing. If pilots show it changes results, add a **separately named** variant (for example
`lrt-decay`) and report both. Do not change `lrt`.

## 4. Techniques considered

| Technique | Fixes | Cost | Proposal |
|---|---|---|---|
| Temporary ejection after failures | F-A, F-B | New shared state; false ejection | Part 1 |
| Recovery after successful requests (counter resets; probe on return) | false or past failures | one probe can fail a request | Part 1 |
| Bounded cold-start exploration (one request in flight to an unmeasured backend) | cold-start pile-up under concurrency; not F-A alone | changes `lrt` | Part 2 variant only |
| Periodic remeasurement of unused backends | F-C | deliberately sends traffic to slower backends | Part 2 variant only |
| Time decay of old latency | F-C | changes `lrt` | Part 2 variant only |
| Failure counted as high latency | F-A, F-B | needs an invented penalty; mixes two signals | Not proposed |
| Automatic retry | — | forbidden (NFR-11) | Excluded |

Failure observations stay separate from successful-latency samples: ejection reads failures, `lrt`
reads successes.

## 5. Smallest follow-up (PB-48)

**Part 1, shared passive ejection.**

1. Fix attribution first: a client cancel or a client body error must not count against a backend.
2. Observe failures at the proxy's single forwarding point. Proposed definition, to approve: connect
   error, response-header timeout, upstream status ≥ 500, upstream failure during the body. Not
   counted: 4xx, client cancel, requests rejected before forwarding.
3. Per backend: consecutive-failure counter, reset by a success. At the threshold the backend leaves
   the eligible set until a time limit passes, then returns.
4. Never leave the pool empty because of ejection (fail open).
5. One optional config block; absent means off, so today's behaviour is unchanged. It is part of
   `config_hash`. Log every ejection and return. No retries. Same code path for all policies.

**Part 2, only if pilots show it is needed:** one named `lrt` variant with a bounded way to remeasure.

**Parameters, all unset:** failure threshold; ejection time and whether it grows; probe on return or
full return; largest ejected share; for Part 2, decay time or exploration interval.

## 6. Pilot design

Separation from evaluation data: pilot seeds and run IDs are distinct from evaluation ones; results go
to `results/pilot/`; no pilot run is reused as an evaluation run; parameters are frozen into one
`config_hash` before any evaluation run (NFR-04); every policy gets the same tuning budget.

A new worker fault mode is needed: workload requests fail while `/readyz` passes, controlled by a
signal with no public control surface (NFR-18).

| Scenario | Injected | Measures |
|---|---|---|
| PF1 | One backend fails from the start | failed requests, time to ejection |
| PF2 | Healthy, then failing, then recovered | failures, time to ejection and to return, share after recovery |
| PF3 | Rare single errors on one backend | false ejections |
| PF4 | One backend slow, then fast again | share before and after (starvation) |
| PF5 | All backends failing | pool never emptied; behaviour is visible |
| PF6 | No faults | no ejections; P95 and share unchanged with the mechanism on |

Run PF1 to PF6 with the mechanism off and on, for each of the six policies. Run length and repetitions
follow NFR-02 and the pilot protocol (blueprint §06). **Before any run, the owner fixes the selection
rule**: the primary metric, the PF3 and PF6 limits a setting must meet, and the candidate values.

## 7. Decisions needed (OQ-42)

1. Shared mechanism (recommended) or `lrt` only?
2. Approve the failure definition.
3. Which candidate values and which selection rule?
4. Add the new worker fault mode?
5. Record ejection counts per run? The run-record fields are fixed in blueprint §07, so adding one
   changes the blueprint.
6. Decide before PB-20 how ejection and HALB's error term coexist.

## Sources

1. <https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/upstream/outlier>
2. <https://github.com/envoyproxy/envoy/blob/main/api/envoy/config/cluster/v3/outlier_detection.proto>
3. <https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/upstream/load_balancing/panic_threshold>
4. <https://nginx.org/en/docs/http/ngx_http_upstream_module.html>
5. <https://nginx.org/en/docs/http/ngx_http_proxy_module.html#proxy_next_upstream>
6. <https://github.com/twitter/finagle/blob/develop/finagle-core/src/main/scala/com/twitter/finagle/liveness/FailureAccrualFactory.scala> and `FailureAccrualPolicy.scala`
7. <https://twitter.github.io/finagle/guide/Clients.html>
8. <https://github.com/twitter/finagle/blob/develop/finagle-core/src/main/scala/com/twitter/finagle/loadbalancer/PeakEwma.scala>
9. <https://linkerd.io/docs/reference/circuit-breaking/>
10. <https://linkerd.io/docs/tasks/rate-limit-aware-load-balancing/>
11. <https://sre.google/sre-book/load-balancing-datacenter/>
12. <https://arxiv.org/abs/2312.10172>
13. <https://doi.org/10.1145/3652892.3654793>

Pages read on 2026-11-29. Sources 9 to 11 and 13 were read through search excerpts; the others as full
pages or source files. The guide [7] says "equal jittered" backoff while the current code [6] uses
exponential jitter; the code is reported above.
