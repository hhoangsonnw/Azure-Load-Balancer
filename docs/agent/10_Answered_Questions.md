# 10 Answered Questions
Decided questions, moved out of `06_Current_State.md` (EV-159). The decisions still bind.
Answered rows keep a short topic; the full question is in git history and the cited evidence entry.
Not auto-loaded: `grep` by OQ or PB ID or keyword before asking a new question or choosing a value.
When an open question is answered, move its row here. IDs are stable (check_trace counts both files).
| ID | Question | Needed by | Default if unanswered | Status |
|---|---|---|---|---|
| OQ-01 | Go module path / repo name | PB-02 | — | answered: `github.com/hhoangsonnw/Azure-Load-Balancer` (EV-19) |
| OQ-02 | Local ports | PB-06 | — | answered: host 127.0.0.1 proxy 18080, workers 18081–18083 (container :8080), Prometheus 19090, Grafana 13000 (EV-28) |
| OQ-03 | How the proxy gets each worker's CPU sample and its age | PB-19 | Agent proposes options in PB-19; owner picks | answered: the proxy reads each worker's `/metrics` every 2 s; the worker adds its uptime and CPU limit (EV-117) |
| OQ-14 | Upper bounds for worker config values (bytes, cpu_rounds, io_wait_ms, and the fault delay and error count) so a bad config fails at startup | PB-49 | None; ask (EV-25) | answered: byte sizes at most 1048576, cpu_rounds at most 1000000, io_wait_ms and fault delay_ms at most 5000, error_count at most 1000 (EV-146) |
| OQ-15 | Reply for an unmapped route | PB-09 | — | answered: the proxy returns 404 with an empty body and contacts no worker (EV-34) |
| OQ-16 | Initial backend eligibility | PB-08 | — | answered: not eligible until 2 consecutive successful readiness probes (EV-34) |
| OQ-17 | Idle connections per backend | PB-09 | — | answered: 100 idle connections per backend (EV-36) |
| OQ-18 | HALB scoring: weighted sum or a two-step rule | PB-20 | Keep the §04 weighted sum (EV-33) | answered: the default, the §04 weighted sum (EV-121) |
| OQ-19 | Proxy server and transport timeouts | PB-09 | — | answered: read header 5 s, read 10 s, write 30 s, idle 60 s; dial 1 s, response header 10 s, idle connection 30 s (EV-36) |
| OQ-20 | Largest request body | PB-09 | — | answered: 1 MiB, then 413 (EV-36) |
| OQ-21 | What active-work accounting stores | PB-10 | — | answered: in-flight request count only; PB-20 adds cost units (EV-38) |
| OQ-23 | End-to-end deadline for a stalled upstream | PB-14 | — | answered: revisited; 15 s overall forwarding deadline, initial provisional default, PB-53 (EV-64, EV-67) |
| OQ-24 | Where the lab proxy runs | PB-11 | — | answered: Compose service, container port 8080, published 127.0.0.1:18080, own config with service names (EV-40) |
| OQ-25 | AC-09 light load and test length | PB-11 | — | answered: 20 requests/s to /light (one every 50 ms) until 10 s after the stop (EV-40) |
| OQ-26 | Revising Phase 1 estimates | PB-12 | — | answered: time is reference only, output and progress matter; agent's reading: no estimate changed (EV-42) |
| OQ-27 | Recording the owner's hours | PB-12 | — | answered: no (EV-42) |
| OQ-28 | Audit wording fixes (F-02, F-09 to F-12) | Audit fixes | — | answered: approve all wording fixes (EV-44) |
| OQ-29 | Audit rule clarifications (F-03, F-06, F-07, F-17, F-18) | PB-13 | — | answered: all four approved (EV-44) |
| OQ-30 | AC-09 test and backend-assignment recording (F-01, F-08) | Audit fixes | — | answered: tighten the test now; assignment recording in PB-18 (EV-44) |
| OQ-31 | Blueprint drill text and subtitle (F-21, F-29) | Audit fixes | — | answered: fix both (EV-44) |
| OQ-32 | AC-09 load-spread check (N-02) | Audit fixes | — | answered: at least 19 requests in every 1 s slot from the stop to 10 s (EV-48) |
| OQ-33 | Backend-assignment evidence in AC-19 (N-03) | PB-18 | — | answered: added to AC-19 (EV-48) |
| OQ-34 | Commit the settings change (F-17) | Audit fixes | — | answered: commit it (EV-48) |
| OQ-35 | PB-13 learning-run load | PB-13 | — | answered: 20 requests/s, 30 s, 10 VUs; forced-drop run 500 requests/s, 1 VU, 5 s (EV-51) |
| OQ-36 | Smooth weighted RR weights | PB-14 | — | answered: optional `weight` per backend in the proxy config, omitted means 1 (EV-52) |
| OQ-37 | Choosing the policy at run time | PB-14 | — | answered: `-policy` flag, `rr` (default), `wrr`, `lr` (EV-52) |
| OQ-38 | Least Response Time sample | PB-15 | — | answered: full reply, forwarding to copy complete; errors, cancels and 5xx not counted (EV-54) |
| OQ-39 | Latency average per backend or per class | PB-15 | — | answered: one average per backend and request class (EV-54) |
| OQ-40 | Ranking an unsampled backend | PB-15 | — | answered: no sample counts as fastest, fewer active requests among them; no idle decay (EV-54) |
| OQ-41 | EWMA factor and P2C seed | PB-15 | — | answered: optional factor in the proxy config, default 0.2; `-seed` flag, default 1, recorded per run (EV-54) |
| OQ-42 | Failure handling and recovery | PB-20 (HALB interaction), PB-24 (all) | — | answered: shared passive health approved in direction, with refinements (EV-59); revised design approved with OQ-49 (EV-77) |
| OQ-43 | Ejected, not-ready backend and the ejection cap (U-1) | PB-48 | — | answered: counts toward the cap; limitation L-1 accepted (EV-64, EV-67) |
| OQ-44 | Stalled backend without a deadline (U-2) | PB-48 | — | answered: forwarding deadline for all requests, 15 s provisional (EV-67); attribution rules approved (EV-77) |
| OQ-45 | ADR-11 proposed points (U-3) | PB-48 | — | answered in principle (EV-64); exact rules of ADR-11 §4 to §6 approved (EV-77) |
| OQ-46 | HALB error-term rules (ADR-11 §9) | PB-20 | None; ask | answered: approved as written in ADR-11 §9 (EV-120) |
| OQ-47 | Approve the pilot-plan §3 load values (before PB-54) and the §4 to §8 values and rules (before PB-50): duration formula and ranges of `o` and `u` (PF2 variation and the 70 s minimum already approved), faulted worker, exposure rule, `lrt` in PF5, F and R, tests X-1 to X-5, the tie and inconsistency rules, repetitions, and the PB-52 pass rule including plain `lrt` out of PF3 there | PB-54 | None; ask | §3 answered: as proposed, two-backend config, 50 VUs, one climb per case (EV-149); §4 to §8 answered: as recommended, X-5 changed to the larger of 5% and 0.1 ms (EV-154) |
| OQ-48 | Enhanced latency baseline values: exploration interval, n, W, s, T, evaluation budget, PF4 delay and timing, decay parameters | PB-51 | None; ask | answered: as recommended, 2 s interval, 10 s decay constant, PF4 `delay_ms` 200 slow from 5 s + `o` to 25 s + `u`, W 30 s, s 10%, n 5, T larger of 5% and 0.1 ms, at most 60 runs (EV-168) |
| OQ-49 | Approval of the ADR-11 design | PB-53 | — | answered: approved at d7561e1 (EV-77) |
| OQ-50 | Run length and validity for fault runs | PB-50 | — | answered: fixed duration and rate for PF5 (EV-64), extended to PF1 and PF2 by OQ-55 (EV-67) |
| OQ-51 | Approve the workload-fault signal pair (proposed SIGALRM on, SIGVTALRM off; SIGHUP would change termination behaviour), the error-count burst method and the worker's signal and count log lines | PB-49 | None; ask (EV-63) | answered: SIGALRM on, SIGVTALRM off; `error_count` bursts re-armed by each off-to-on; the log lines of ADR-11 §14 (EV-146) |
| OQ-52 | Slow start after HALF-OPEN to CLOSED (U-5) | PB-48 | — | answered: HALB ramps after a successful probe and after readiness recovery; baselines unchanged (EV-64, EV-67) |
| OQ-53 | Which policies slow-start on readiness | PB-22 | — | answered: HALB only; the five baselines select as ordinary (EV-67) |
| OQ-54 | Passive health in the evaluation configuration | OQ-49 | — | answered: on in the primary configuration with identical settings; events for every E05 run; matched off runs if ejection affects E05 (EV-67) |
| OQ-55 | PF1 and PF2 run length under `lrt` | OQ-49 | — | answered: fixed duration, rate, fault timing and paired seeds for all PF1 and PF2 configurations (EV-67) |
| OQ-56 | Enhanced latency baseline and the `lrt` factor | PB-51 | — | answered: factor 0.2, no dependency on PB-24; an included variant runs the scenarios plain `lrt` runs; PB-52 depends on PB-51 (EV-67) |
| OQ-58 | Which policies ramp a new worker | PB-22 | — | answered: only HALB ramps a newly added worker, with the PB-22 mechanism (EV-70) |
| OQ-59 | What `detection_s` measures | PB-24 | — | answered: detection_s is active-readiness exclusion; passive ejection and effective exclusion recorded separately (EV-70); origins and representation approved (EV-77) |
| OQ-60 | Where k6 runs | PB-16 | — | answered: Compose service pinned to its own CPUs; image `grafana/k6:2.4.0` approved (EV-79) |
| OQ-61 | Pilot warm-up length | PB-16 | — | answered: 30 s (EV-79) |
| OQ-62 | PB-16 verification load | PB-16 | — | answered: 200 requests/s, 60 s measured, 50 pre-allocated VUs (EV-79) |
| OQ-63 | Generator CPU rule | PB-17 | — | answered: any sample above 80% of k6's two CPUs (160% in docker stats) in the measured phase invalidates; mean and peak recorded (EV-82) |
| OQ-64 | What `config_hash` covers | PB-17 | — | answered: the proxy and worker config files only (EV-82) |
| OQ-65 | Runs with uncommitted changes | PB-17 | — | answered: `-dirty` suffix and run_valid = false (EV-82) |
| OQ-66 | Where run outputs go | PB-17 | — | answered: folder per run `results/raw/<run_id>/`, one row in `results/runs.csv` (EV-82) |
| OQ-67 | PB-17 blocked: pilot script hang | PB-17 | — | answered: one extra fix round, process-group isolation in the Go tool (EV-85) |
| OQ-69 | Late Ctrl-C marking a run invalid | PB-17 | — | answered: accept and document it (EV-87) |
| OQ-70 | PB-47 capacity measurement | PB-47 | — | answered: one worker, E04 mix, steps of 100 requests/s; highest valid step with 10,000 successes and 99% success (EV-91) |
| OQ-71 | PB-47 latency-run load | PB-47 | — | answered: 3 × 50% of the lowest weak-worker sustainable rate, 30 s warm-up, 50 VUs (EV-91) |
| OQ-72 | PB-47 runs per setup | PB-47 | — | answered: 3 runs per setup, rotated order (EV-91) |
| OQ-74 | PB-53 blocked: rewritten tests rejected | PB-53 | — | answered: restore the earlier tests, change only the two timing values, then QA and review (EV-98) |
| OQ-75 | Class of a complete reply that crosses the forwarding deadline | PB-48 | None; ask (EV-105) | answered: keep neutral, as the §13 table gives it (EV-106) |
| OQ-76 | Class of a reset before headers during an upload | PB-48 | None; ask (EV-105) | answered: ambiguous for both framings (EV-106) |
| OQ-77 | A failed recovery probe is reported as `ejected` after `probe_result`; ADR-11 §8 names no reopen event, and this affects the run-length field and first-ejection time of the event file | PB-49 | None; ask (EV-105) | answered: a failed probe writes `probe_result` only; `ejected` means CLOSED to OPEN (EV-146) |
| OQ-78 | Half-close or malformed reply during an unfinished upload | PB-48 | None; ask | answered: keep ambiguous, a known limitation (EV-107) |
| OQ-79 | Prometheus and Grafana image versions | PB-18 | None; ask | answered: those two tags (EV-110) |
| OQ-80 | Where the proxy serves its metrics | PB-18 | None; ask | answered: `/metrics` on the existing listener (EV-110) |
| OQ-81 | Whether PB-18 implements `make lab` | PB-18 | None; ask | answered: yes, a small `make lab`; the quick start stays in PB-31 (EV-110) |
| OQ-82 | Prometheus scrape interval | PB-18 | None; ask | answered: every 2 s (EV-111) |
| OQ-83 | Grafana provisioning files and the no-YAML rule | PB-18 | None; ask | answered: allow the two Grafana provisioning files, JSON syntax inside, as an exception (EV-111) |
| OQ-84 | When the backend assignment record is on | PB-18 | None; ask | answered: on in `make lab` and the failover check, off in pilot and measured runs unless asked (EV-111) |
| OQ-86 | Time limit for one worker CPU sample read | PB-19 | — | answered: 1 s (EV-117) |
| OQ-87 | Under which routing policies the proxy samples worker CPU | PB-19 | — | answered: all (EV-117) |
| OQ-88 | HALB class reference latencies and concurrent capacity before PB-24 calibrates them | PB-20 | — | answered: required config fields with no default; the lab configs get none (EV-121) |
| OQ-89 | One concurrent capacity for all workers, or one per worker | PB-20 | — | answered: one for all (EV-121) |
| OQ-90 | Latency term of a worker with no latency sample for the class | PB-20 | — | answered: the class reference, so the term is 0.5 (EV-121) |
| OQ-91 | CPU term of a worker with no CPU reading, until PB-21 adds the fallback | PB-20 | — | answered: CPU is left out of that choice for both candidates; a reading of any age is used (EV-121); replaced by OQ-93 when PB-21 lands (EV-128) |
| OQ-92 | Repeated JSON keys in configs | PB-20 | None; ask (EV-122) | answered: accept, record, and propose a new backlog item to reject them everywhere, hash included (EV-123) |
| OQ-93 | Which CPU data triggers the HALB fallback | PB-21 | — | answered: either of the two compared workers; data older than 6 s, or no reading at all, triggers the fallback; this replaces OQ-91's "leave CPU out" (EV-128) |
| OQ-94 | What "Least Requests" means for a fallback choice | PB-21 | — | answered: the existing Least Requests policy over all eligible workers, ties rotating (EV-128) |
| OQ-95 | Who flags runs with fallback above 5% of decisions | PB-21 | — | answered: PB-23's run records; PB-21 only exports the counter `proxy_halb_fallback_total` (EV-128) |
| OQ-96 | Shape of the HALB slow-start ramp inside the two-choice pick (AC-25, NFR-13) | PB-22 | — | answered: linear from 0 to 1 over the window; a ramping worker enters the two-choice draw with weight r(t) = elapsed / window; scoring of the two drawn workers unchanged; no floor (EV-131) |
| OQ-97 | Which workers ramp (AC-25, OQ-58) | PB-22 | — | answered: after a readiness recovery and after a successful passive probe only; the startup set joins at full weight; the "new worker" path waits for the Azure rediscovery item, where workers can first be added (EV-131) |
| OQ-98 | How the slow-start window is configured | PB-22 | — | answered: optional `halb.slow_start_ms`, default 30000, part of `config_hash` (EV-131) |
| OQ-101 | Confirm the two agent readings of OQ-96 and OQ-94: the ramp is an admission probability r (not a draw weight), and while a ramp is active the stale-CPU fallback runs over the admitted workers (EV-133) | PB-23 | Keep both as built | default used: keep both as built (EV-142) |
| OQ-102 | Keys that differ only in letter case (AC-56) | PB-55 | None; ask | answered: yes, in every config object except the route paths inside `routes` (EV-136) |
| OQ-103 | Provisional HALB values for the lab configs (class reference latencies, capacity units) before PB-24 calibrates them | PB-23 | None; ask | answered: 2 / 7 / 25 ms, capacity 17, provisional (EV-142) |
| OQ-104 | Offered load and worker setup of the fixed-seed benchmark | PB-23 | None; ask | answered: 1050 requests/s, E04 mix, equal workers (EV-142) |
| OQ-105 | How a run with fallback above 5% of decisions is flagged in the run record | PB-23 | None; ask | answered: flag in checks.json, run stays valid (EV-142) |
| OQ-107 | A worker that logs a fault signal long after the host sent it still gives a valid run; only `difference_ms` shows it (EV-147). Add a bound, and what value? | PB-50 | Keep: no bound, check `difference_ms` | answered: no bound (EV-154) |
| OQ-109 | In PF2 the faulted worker can get no `lrt` traffic, so the exposure rule of pilot plan section 4 repeats once and stops (EV-156). Leave an unexposed (PF2, `lrt`, seed) group out of F and R for all settings, remove `lrt` from PF2 (changes AC-47), or keep the rule? | PB-50 | None; ask (EV-156) | answered: leave the group out of F and R for all settings, no repeat or stop (EV-157) |
| OQ-111 | In PF5 (all workers fail) `lrt` can send one worker no request, so the exposure rule of pilot plan section 4 repeats once and stops. What then? | PB-50 | None; ask (EV-162) | answered: record it, leave the (PF5, `lrt`, seed) group out of the exposure rule, no repeat or stop (EV-162) |
| OQ-112 | In PF1 `lrt` can send the faulted worker no request, so the exposure rule of pilot plan section 4 repeats once and stops. What then? | PB-50 | None; ask (EV-164) | answered: as PF2 (EV-157): leave the (PF1, `lrt`, seed) group out of F for all settings, no repeat or stop (EV-164) |
| OQ-113 | AC-47 says no value or rule changes after data are seen, but exposure exceptions were decided after data were seen (EV-157, EV-162, EV-164). Record an exception, or amend AC-47? | PB-50 done | None; ask (EV-165) | answered: record an owner exception; AC-47 text unchanged (EV-166) |
| OQ-114 | PB-51 choice rule between bounded remeasurement and idle decay, and the decay form | PB-51 | None; ask | answered: as proposed (EV-169): probes bounded by time, at most one per backend per 2 s from its last sample or probe; decay means the average counts as unmeasured once its last sample is older than 10 s; choose the design that sends fewer deliberate requests to the slower backend in the same deterministic test and needs no PB-24 value, tie goes to remeasurement |
| OQ-115 | PF6 criterion of AC-48: aggregation over the 5 paired seeds | PB-51 | Keep the median reading and also report every-seed (EV-170) | answered: median of (delta - T) <= 0 as X-5, with the every-seed result also printed and not used (EV-171) |
| OQ-116 | `lrt-decay` herd on expiry (all concurrent picks go to the expired backend until a reply returns) | PB-51 | Accept and measure | answered: accept as a documented limit and measure it in the pilot (worker1 assignments in the fault window, dropped share per run) (EV-171) |
| OQ-117 | Stage 4: a run still "not exposed" after its repeat: stop and ask, or record and continue | PB-52 | Pilot plan §4: stop and ask | answered: record and continue, policy reads `not shown`, owner decides after all runs (EV-179) |
| OQ-118 | Stage 4 `NOT PASSED` only through unexposed cases: does `f5-c2000` enter the freeze? | PB-52, PB-24 | None; ask (EV-181) | answered: yes, for all seven policies with passive health on; `lrt` PF2 and `lrt-decay` PF3a, PF3b2 stay `not shown` (EV-182) |
| OQ-22 | An early upstream reply (e.g. 413) stays buffered while a known-length upload is incomplete, until the upload ends or the server read timeout (10 s) passes (Go `ReverseProxy` body close; PB-09 path, no AC covers it). Fix, or accept? | PB-24 | None; ask (EV-39) | answered: accept and document as a known limit; experiments send no request bodies (EV-186) |
| OQ-57 | An included latency variant is evaluated at factor 0.2, while the blueprint sweeps plain `lrt`'s factor on later pilots: in formal runs, do both keep 0.2, or may they differ (reported as a confound)? | PB-24 | None; ask (EV-67) | answered: plain `lrt` takes the swept factor; `lrt-decay` stays at 0.2; a difference is reported as a confound (EV-186) |
| OQ-68 | A `docker stats` call that hangs until the measured phase ends leaves part of it unsampled and the run still valid (review of PB-17). Add a limit (call time, gap or sample count), and what value? | PB-24 | Keep EV-83: no minimum, the sample count is recorded | answered: a run is invalid if any gap between load-generator CPU samples in the measured phase exceeds 10 s (EV-186) |
| OQ-73 | At 50% of the weak worker's sustainable rate, method A did not throttle and all-class latency matched the unweakened setup (EV-93). What offered load does E05 use relative to the weak worker's capacity, and is latency also recorded per request class? | PB-24 | None; ask (EV-93) | answered: E05 offers 70% of the unequal pool's capacity (two full workers plus the weak one, calibrated E04 mix); latency is also recorded per request class (EV-186) |
| OQ-85 | Do measured runs keep Prometheus and Grafana running? Today a pilot run does not stop them, and the run record does not say whether they ran | PB-24 | None; ask (EV-112) | answered: monitoring is off in measured runs and the run script refuses to start while it runs (EV-186) |
| OQ-100 | `halb.slow_start_ms` has no upper bound (9223372036854775807 loads and the ramp never ends). Pick a bound, or accept (like OQ-14 for worker values)? | PB-24 | Accept, no bound (EV-133) | answered: accept, no upper bound (EV-186) |
| OQ-106 | At 1050 requests/s with 50 VUs every benchmark run dropped requests and two of the first six exceeded 1% (EV-143). Do evaluation runs keep 50 VUs, and what host conditions are required before a run? | PB-24 | None; ask | answered: 50 VUs; every run needs AC power, the lid open and 1-minute load below 6 (EV-186) |
| OQ-108 | One burst of dropped requests ends a capacity climb (`pb54-two-4200`, EV-150). Should PB-24's capacity climbs confirm a failing step before ending, and by what written rule? | PB-24 | None; ask | answered: best of three: a failing climb step gets two more runs; two failures end the climb (PB-24 climbs; AC-52 unchanged) (EV-186) |
| OQ-110 | A run that overlaps a Mac sleep can be recorded valid (EV-161). Should the run record detect host sleep and invalidate the run, and by what written rule? | PB-24 | None; ask. Until then keep the lid open and check `pmset -g log` | answered: run under `caffeinate` and mark the run invalid if the system log shows a sleep during it (EV-186) |
| OQ-119 | AC-27 and NFR-04 freeze the declared ablation configurations with the primary one, but HALB has no switch for fixed weights, no request classes or minimum over all workers (only `error_awareness`), and PB-29, which names them, runs after PB-27. Who builds the switches, and when? | PB-24 | None; ask (EV-185) | answered: new item PB-56 builds the three switches; PB-24 cannot freeze before it is done (EV-186); definitions delegated and built (EV-194, EV-195) |
| OQ-120 | Which request mix sets RR sustainable capacity (E04 mix, light only as in PB-54, or both)? | PB-24 | None; ask (EV-185) | answered: both: light capacity for E01 to E03, E04-mix capacity for E04 and E05 (EV-186) |
| OQ-121 | How are the per-class cost units calibrated (blueprint gives only the initial 1/4/2)? | PB-24 | None; ask (EV-185) | answered: per-class one-worker sustainable rate; cost = light rate / class rate, rounded (EV-186). **Superseded 2026-12-08 (EV-194):** that rate was the load generator's limit; cost = median ratio of CPU time per request at 150 requests/s, relative to `light`, rounded, minimum 1 |
| OQ-122 | Calibrated concurrent capacity is the cost in flight before P95 'rises sharply': what rise, measured how? | PB-24 | None; ask (EV-185) | answered: cost in flight at the last load step where P95 stays under twice its idle value (EV-186) |
| OQ-123 | Class reference latency is the 'typical' latency on an unloaded worker: which statistic, load and sample size? | PB-24 | None; ask (EV-185) | answered: median at 20 requests/s per class through the proxy, 10,000 successful requests each (EV-186) |
| OQ-124 | Blueprint §04 sweeps LRT's EWMA factor on the pilots used for HALB: which values, and what selection rule? | PB-24 | None; ask (EV-185) | answered: sweep 0.1, 0.2, 0.5 with 5 paired runs each on the E04 mix; lowest median P95 wins (EV-186) |
| OQ-129 | AC-58 and the PB-57 plan disagree on traffic requests while an operation runs | PB-57 | None; ask (EV-208) | answered: refuse starting or changing traffic, always accept a stop (EV-208) |
