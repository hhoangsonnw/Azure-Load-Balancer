# PB-24 calibration plan (AC-27, NFR-01 to NFR-04)

Written before any PB-24 run. Rules marked **[owner]** were picked on 2026-12-07 (EV-186).
Rules marked **[P]** were proposed by the agent and approved by the owner on 2026-12-07 (EV-187).
Values from earlier work are marked with their source. A run name is used once; every run is kept.

## 1. Conditions for every run
- [owner] 50 VUs, AC power, lid open, 1-minute load below 6.
- [owner] Prometheus and Grafana off; the run script refuses to start while they run. [owner, EV-189] Any running Prometheus or Grafana container counts, whichever project started it.
- [owner] Runs execute under `caffeinate`; a sleep during a run makes it invalid.
- [owner] A gap above 10 s between load-generator CPU samples in the measured phase makes a run invalid.
- Clean tree, one `git_commit`, no commit while a stage runs; 30 s warm-up (existing rules).
- [P] Proxy settings: `config/pb50/proxy-f5-c2000.json` (passive health on, EV-182), policy `rr` unless stated.
- [P] Per-class and one-worker climbs (steps 3 and 4) use 200 VUs: with 50 VUs and the 20 ms I/O wait the generator, not the worker, would set the I/O limit.
- [owner, EV-189] Idle, reference-latency and sweep runs also need at least 99% success and successful requests in every class of their mix, or no value is derived from them.
- [owner, EV-189] A climb whose final step logged a host network error (network unreachable, no route to host, no such host) is refused and rerun.

## 2. Pool capacity, Round Robin ([owner] both mixes)
- Three equal workers through the proxy; `light` climb, then `e04` climb.
- A step passes when the run is valid, has at least 10,000 successes and at least 99% success.
- [owner, EV-191] PB-24 climbs (all sections) go coarse then fine: 100, then +1000 until a step fails; then from the last passing rate in steps of 100, stopping below the coarse rate that failed. The final step, for every refusal and knee rule, is the lowest failing rate. Skipped rates are not tested.
- [owner] A failing step gets two more runs; two failures of the three end the climb. AC-52 (PB-54) is unchanged.
- Capacity = highest passing rate. `light` serves E01 to E03; `e04` serves E04.
- [owner, EV-188] A pool climb is only a lower bound, and is not used, if the generator's CPU was over 80% in its final step. Otherwise a proxy-limited rate counts as pool capacity.
- [owner, EV-188] Any climb (all sections) is refused if its final step holds a run invalid for a reason other than load; it is rerun under a new name. Load reasons are: dropped share, fewer than 10,000 successes (k6 exit 99) and generator CPU.

## 3. Cost units ([owner] per-class one-worker capacity)
- One worker, direct (as PB-47), same climb rule, one climb each for `light`, `cpu`, `io`.
- Cost = light rate / class rate, rounded to an integer; [P] minimum 1, half rounds up.
- [P] If a climb ends because the generator reached its limit (k6 CPU above 80%, or drops with the worker's CPU not saturated), the rate is only a lower bound: stop and ask the owner.
- [owner, EV-191] Drops raise that question only if a failing run of the final step did not fail on latency, or dropped more than 1%.

## 4. Concurrent capacity ([owner] 2x idle P95)
- [P] One worker, direct, E04 mix. Idle P95 per class: 20 requests/s, 10,000 successes.
- [P] Climb with the section 2 steps. The knee is the first step where any class's P95 exceeds twice its idle P95 in two of three runs. Per class, because the overall P95 of this mix is set by the I/O requests and would hide CPU queueing.
- [P] Capacity units = sum over classes of (achieved rate × mean latency in seconds × cost) at the last step below the knee (Little's law), rounded to an integer. [owner, EV-191] With several passing runs at that step, compute each and take the mean before rounding.

## 5. Reference latencies ([owner] median, 10,000)
- Per class, 20 requests/s through the proxy, three equal workers, 10,000 successes.
- [P] Value = median, rounded to 0.1 ms.

## 6. LRT factor sweep ([owner] 0.1, 0.2, 0.5; lowest median P95)
- [P] Equal workers, E04 mix, 50% of the step 2 `e04` capacity, 60 s measured and at least 10,000 successes, seeds 1 to 5, factor order shuffled per seed.
- [P] Tie: 0.2. The P95 spread across the five runs is recorded as pilot spread.
- [owner] `lrt-decay` stays at 0.2; a different `lrt` factor is reported as a confound.

## 7. E05 offered load ([owner] 70% of the unequal pool)
- [P] One-worker E04 climbs, unweakened and weak (`WEAK=a`, worker1 at 0.5 CPU, ADR-10).
- Load = 0.7 × (2 × unweakened rate + weak rate), rounded to the nearest 10 requests/s [P].
- [owner] Latency is also recorded per request class; all-request P95 stays primary.

## Reruns
- [owner, EV-191] The idle, reference or sweep stage may each be rerun alone under a new name; a new idle run still requires a new knee climb.

## 8. Freeze (after PB-56)
- [P] One primary file for all seven policies (`halb` values, `passive_health`, `lrt_decay`).
- [P] If the sweep picks a factor other than 0.2, `lrt-decay` gets its own file and hash (one field, `lrt_ewma_alpha`, serves both). This is an exception to "one frozen config_hash" (NFR-04).
- Matched passive-off file and the ablation files, each with its recorded hash (AC-27).
- `config_hash` covers the proxy and worker config files only; the evidence entry also records `git_commit` and the weak-worker overlay.

## Cost
Rough, not measured. The first estimate (5 to 8 hours) assumed too little: PB-54's three-worker climb alone took 131 runs in steps of 100 (EV-150). Coarse-then-fine climbs (EV-191) cut the run count; the new total is not estimated until the first climb has run.
