# PB-24 amendment: capacity, E04 pool, virtual users, alpha, reporting (2026-12-08, EV-213; AC-27, NFR-01, NFR-02, NFR-04)

Approved by the owner from `2026-12-08-pb24-followup-proposal.md`. Written and committed before any of the new
runs. It changes only what is listed; everything else in the earlier PB-24 documents stays. Old runs, values and
frozen hashes are kept as history. All new runs are pilot data.

Common to both climbs: all new runs on one clean commit; config `config/pb50/proxy-f5-c2000.json`, policy `rr`,
seed 1, E04 mix, worker config `config/worker.json`; AC power, lid open, 1-minute load below 6; a run passes when
it is `run_valid`, has at least 10,000 successes and at least 99% success; warm-up 30 s and duration as in the
existing climbs; a step whose first run fails gets two retries and passes with two passes of three; run names
are used once.

## A. Concurrent capacity
1. Idle run: worker 1 direct, 20 requests/s, 50 virtual users. Limit L = 2 x its `cpu` class P95.
2. Climb: worker 1 direct, 200 virtual users, 1,100 requests/s and up in steps of 100. A run also fails when its
   `cpu` class P95 is above L. Only the `cpu` class is judged.
3. Knee: the first failing step, if at least two of its runs are valid and above L. Stop there.
4. Stop with **no knee** if the first failing step fails for any other reason, or if 1,100 is the first failing
   step. Choose no value and ask the owner.
5. At the step below the knee, add runs until it has three (`-r2`, `-r3`). All three must pass. Otherwise **no
   accepted value**.
6. For each of the three runs: sum over classes of (successful count x mean latency in seconds x cost) divided by
   the measured seconds. Cost units 1 / 14 / 1. Accept only if every value is within 20% of the mean of the three.
   Capacity = the mean, rounded half up. No retry, and the value is used even if one `cpu` request (14) exceeds it.
7. The ignore-request-class capacity is computed from the same three runs with costs 10 / 10 / 10.

## B. E04 pool capacity
Pool through the proxy, 200 virtual users, 4,000 requests/s and up in steps of 100, until a step fails. Result =
highest passing rate. It is **worker capacity** only if, in every failing run of the last step, each of the three
workers used at least 0.95 core and generator CPU was within its limit (the existing E05 saturation rule);
otherwise it is a **testbed limit**. E04 offers 50% of the result. If 4,000 fails, there is no result: ask.
E01 to E03 keep the `light` loads; 12,400 is a testbed limit and supports no claim about worker saturation.
E05 stays at 2,940 requests/s.

## C. Virtual users
Every evaluation run uses 200 virtual users, for every policy. This replaces the number in OQ-106 only; the host
conditions stay.

## D. Alpha
`lrt_ewma_alpha` is 0.2 in every file of `config/frozen/`. Applied after A, as one new freeze that records the old
and new `config_hash` of each file.

## E. A policy that cannot hold the common load
NFR-01 is unchanged: such a run stays `run_valid=false`, is kept and is listed under one label.
- **measurement invalid:** generator CPU above its limit, a host condition broken, or the `rr` run of the same
  scenario, load and block also fails. Fix the setup and rerun the whole block.
- **not sustained:** more than 1% dropped while generator CPU is within the limit and that `rr` run passes. Report
  dropped share and success rate; report its latency apart and never compare it as equal.

Every policy gets the same load. No policy gets a lower rate.

## F. Second capacity attempt (written after the result of A was seen; EV-218)

Section A ran once and gave no accepted value (EV-217): two runs at 1,200 requests/s gave about 24 and 25 units
and the third 38.5. This section is therefore **not blind to data**. Every report of a capacity from it must say so
and give the result of A beside it. Approved by the owner before any run under it.

1. Fresh collection under its own run names: idle run and knee climb exactly as A.1 to A.4. The existing rules for
   host or setup faults in a climb stay.
2. At the step below the knee, five runs in total: the climb's own attempts there plus further attempts up to `-r5`.
3. All five must be `run_valid` with at least 10,000 successes and at least 99% success. At least four of the five
   must have `cpu` class P95 at or below L.
4. Each run's value as A.6. Capacity = the **median** of the five, rounded half up. Accept only if at least four of
   the five are within 20% of that median.
5. Ignore-request-class capacity = the median of the same five runs with costs 10 / 10 / 10, rounded half up.
6. **No third attempt.** If this gives no knee or no accepted value, the frozen capacity stays 7 and is reported
   as a declared limit that was not confirmed by measurement.

Section B (E04 pool) is not repeated. Section D is applied afterwards, as one freeze.
