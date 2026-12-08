# PB-24 follow-up: proposal for the open points (2026-12-08; AC-27, NFR-01, NFR-02, NFR-04; EV-207)

**Status: proposal. Nothing here is decided or applied. No new run was made and no frozen file changed.**
All figures come from existing pilot runs, none of which is evaluation data.

## Findings

**Item 6, added ablation files: check passed.** The `config_hash` of all eleven files in `config/frozen/`
(each with `config/worker.json`) equals the hash recorded in the evidence log. Against `proxy.json`:
error-awareness-off changes `halb.error_awareness` (its passive-off match also drops `passive_health`);
fixed-weights and score-all add one switch each; ignore-class adds its switch and the single-class cost,
capacity and reference values; the weak-worker files add only the weights 8/17/17 (and drop `passive_health`
in the passive-off one); the `lrt-decay` files change only `lrt_ewma_alpha`.

**Item 8, `lrt` concentration: confirmed.** Healthy window before the fault in `pb51-evaluation-pf4-*` (5 seeds
each, `light`, 2,050 requests/s, assignment log on):

| Policy | Busiest worker's share per 100 ms (median) | Share over the window, largest to smallest |
|---|---|---|
| `lrt` | 100% | 100 / 0 / 0 |
| `lrt-decay` | 100% | 84 / 16 / 0 |

E04 mix, CPU cores used by the three workers:

| Run | Policy, requests/s | Cores | `cpu` class P95 |
|---|---|---|---|
| `pb24-pool-e04-2100` | `rr`, 2,100 | 0.42 / 0.42 / 0.41 | 6 ms |
| `pb24r1000-lrt-a2-s2` | `lrt`, 1,000 | 0.03 / 0.57 / 0.01 | 9 ms |
| `pb24-lrt-a2-s1` (invalid) | `lrt`, 2,000, 50 VUs | 0.34 / 0.52 / 0.29 | 130 ms |
| `pb24v200-lrt-a2-s1` (invalid) | `lrt`, 2,000, 200 VUs | 0.33 / 0.49 / 0.34 | 558 ms |

The code does what the blueprint says: lowest smoothed latency, active requests only on exact ties. So in-flight
load almost never counts, and new requests follow one worker until its average rises. That this causes the high
latency at 2,000 is an **inference**: those two runs logged no assignments.
**Proposal: change nothing in `lrt`.** Report the behaviour as a result.

**Item 2, why capacity 7 is weak.** The knee fired at 600 requests/s on `light` P95 alone (3.17 ms against a
limit of 2 x 1.27 ms). There the worker used 0.40 of a core and `cpu` P95 had not risen. The same worker is
CPU-limited at about 1,700 requests/s.

**Item 7, what each "capacity" is.**

| Number | What stopped the climb | What it measures |
|---|---|---|
| `light` pool 12,400 | dropped requests, workers at 0.14 core | the testbed, not the workers |
| E04 pool 4,000 | dropped requests at 50 VUs, workers at 0.8 core | 50 VUs, before the workers are full |
| One worker 1,700, weak 800 | worker at its full CPU limit | the worker |

## Proposals

**P1. New capacity rule (item 2).** Keep the approved method (one worker, E04 mix, 2 x idle P95 in two of three
runs, Little's law) but judge the `cpu` class only, the class bound by the worker's CPU. Written after seeing the
old data; no HALB comparison is used.
- Fresh runs: one idle run, then a climb from 1,100 in steps of 100, three runs at the knee step and the step below.
- Stop at the knee; or at the first step that breaks NFR-01, and then report "no knee" and choose nothing.
- Accept only if each of the three values below the knee is within 20% of their mean (new threshold, proposed).
- The value is used as measured, even if one `cpu` request (14 units) still exceeds it. No retry.
- About 15 runs, about 30 minutes.

**P2. Common alpha 0.2 (item 4).** Apply after P1, as one new freeze that records old and new hashes. Only `lrt`
and `lrt-decay` read this value. `proxy.json` then equals `proxy-lrt-decay.json` byte for byte (also the two
passive-off files), which removes one exception to the single hash of NFR-04.

**P3. Loads (item 7, OQ-125).**
- E01 to E03 (`light`): keep the loads, name 12,400 the "testbed limit", and claim nothing about worker saturation
  from them. Alternative: move them to the E04 mix, which changes the experiment design.
- E04: use 200 VUs and repeat the pool climb from 4,000 (about 12 runs). Count it as worker capacity only if the
  workers are at their CPU limit when it stops; otherwise name it a testbed limit. E04 load stays 50% of the
  result, so it does not go down.
- E05 stays at 2,940 requests/s: it already comes from worker limits.
- 200 VUs for every policy in every evaluation run amends OQ-106 (50 VUs).

**P4. A policy that cannot hold the common load (item 7, OQ-126).** Fixed before any evaluation run. NFR-01 is
unchanged: such a run stays `run_valid=false`. Every one is listed, under one of two labels:
- **measurement invalid:** generator CPU above 80%, a host condition broken, or the `rr` control of the same block
  also fails. Fix the setup and rerun the whole block.
- **not sustained:** over 1% dropped while generator CPU is within the limit and the `rr` control passes. This is a
  result: report dropped share and success rate; report its latency separately and never compare it as equal.
- Same load for all policies. No lower rate for one policy.

## Decisions needed
1. P1: approve the rule and its runs?
2. P2: approve the new freeze after P1?
3. P3: E01 to E03 stay on `light`, and 200 VUs?
4. P4: approve the two labels?
5. Optional: one `lrt` run at E04 2,000 with the assignment log, to test the inference in item 8?
