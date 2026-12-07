# PB-24 amendment: cost units from CPU time per request (AC-27, NFR-01 to NFR-04)

Written 2026-12-08, before any run of this method. Approved by the owner on 2026-12-08 (unattended
shift message). Replaces section 3 of `2026-12-07-pb24-calibration-plan.md`, and the "stop and ask"
rule there, for cost units only.

## 1. Why the old method failed (existing data, kept unchanged)
Section 3 defined cost = one-worker `light` sustainable rate / class sustainable rate. At
`git_commit` 3b067b7, direct to `worker1`, 200 VUs:

| Run | Worker CPU (of 1 core) | Generator CPU mean / peak (limit 160%) | Dropped | p50 / p95 ms |
|---|---|---|---|---|
| pb24-cost-light-12200 (passed) | 0.287 | 124 / 138 | 0.90% | 0.22 / 11.4 |
| pb24-cost-light-12300 | 0.301 | 129 / 162 | 2.31% | 0.25 / 13.1 |
| pb24-cost-light-12300-r2, -r3 | 0.282 | 122-123 / 126-131 | 1.02-1.32% | 0.21 / 11.8 |
| pb24-cost-cpu-300 (passed) | 0.846 | 5 / 9 | 0 | 2.88 / 3.65 |
| pb24-cost-cpu-400 | 1.000 | 6 / 10 | 11.3% | 571 / 585 |

For `light` the worker was never near full. k6 logged "Insufficient VUs, reached 200 active VUs":
the limit is on the load-generating side (VU pool and k6 on two cores). **Not yet separated:** which
of those two dominates (diagnostic, section 5). So 12,200 is a lower bound, not a worker capacity.
`io` climbs are limited the same way if the worker stays far below one core.

**Disclosure:** CPU readings from these climbs were seen before this method was written. They are
not used for any cost value.

## 2. What a cost unit means now
Relative **CPU demand** of one request **at 150 requests/s**, `light` = 1. It is **not** total resource use: I/O waiting,
open connections, memory and concurrency pressure are separate and are not represented.

## 3. Measurement
- Direct to `worker1`, `WEAK=none`, `config/worker.json`, `config/pb50/proxy-f5-c2000.json`, policy
  `rr` (the proxy only health-checks and samples CPU), 50 VUs, 30 s warm-up, **120 s** measured,
  `MIN_SUCCESS=10000`, monitoring off, AC power, lid open, 1-minute load below 6, one `git_commit`.
- **Same offered rate for every class: 150 requests/s.** Rule: half of the highest passing `cpu`
  rate (300, pb24-cost-cpu-300). It gives 18,000 requests per run.
- CPU time: Docker's `cpu_usage.total_usage` (user + system) between the start and end of the
  measured phase, already recorded as `worker_cpu_cores`. Warm-up is outside the window.
- Background: mean `worker_cpu_cores` of `worker2` and `worker3` in the **same run** (same health
  probes and CPU sampling, no requests).
- `cpu_seconds_per_request = (worker1_cores - background_cores) / (successful_requests / 120)`.
- **5 blocks.** Each block runs `light`, `cpu`, `io` once, in the order given by
  `random.Random(block).shuffle(["light","cpu","io"])`; run seed = block number.
- **Exact procedure:** `docs/research/2026-12-08-pb24-cost-runs.py cost` (then `rate-check`, then
  `generator-check`). Run names `pb24-cpucost-<class>-b<block>`, scenario `pb24-cpucost-<class>`. It
  waits for AC power and load below 6 before each run and requires a clean tree. Start it as
  `caffeinate -is python3 docs/research/2026-12-08-pb24-cost-runs.py <stage> [prefix]`. The prefix
  (default `pb24`) replaces `pb24` in run names so a stopped stage can be repeated; the analysis uses
  exactly one complete prefix. **Runs are made at the campaign commit 3b067b7, before anything is committed.** This
  document and that script are fixed by their SHA-256, recorded in the handover before the first run.

## 4. Acceptance rules, fixed now
A run counts only if all hold:
1. `run_valid` (NFR-01 included) and config hash and `git_commit` match.
2. No failed request; successes at least 10,000 and within 1% of rate × 120 (18,000 at 150/s).
3. `worker1` throttled periods 0 and `worker1` cores at most 0.7. For the rate check of section 5 only,
   the limit is 0.85 (set before data: the `e04` run at 1,000/s is estimated near 0.70).
4. CPU readings exist for all three workers; `worker1` cores at least 5 times the background.

- A rejected run is kept and repeated at once under a new name (`-r2`, `-r3`). A third rejection of
  one class in one block stops the stage, and **a stopped stage yields no value**: the cause is
  investigated, the decision recorded, and the whole stage repeated under new names.
- Per block: ratio = class CPU per request / `light` CPU per request.
- **Cost unit = median of the 5 block ratios**, rounded half up to an integer, minimum 1. All 5
  blocks must complete.
- Report per-run CPU per request, background, unrounded ratios, minimum and maximum, rounded value.
- The values 1 / 4 / 2 are not used anywhere in this method.

## 5. Checks that never change the values
**Rate dependence is large and known.** Reviewer's figures from the existing climbs, idle workers
subtracted, CPU per request: `light` 473 us at 100/s, 112 us at 1,100/s, about 23 us at 12,200/s;
`io` 455 us then 137 us; `cpu` 3.69 ms at 100/s, 2.82 ms at 300/s. So `cpu`/`light` is about 8 with
both at 100/s and about 25 with `light` taken at 1,100/s.
- **Kept: one common rate of 150 requests/s.** The owner asked for identical traffic conditions
  across classes ("Use identical worker configurations and controlled, sustainable traffic conditions
  across request classes", owner message of 2026-12-08), and `cpu` cannot run near the operating rate. Rates matched to each class's share
  were rejected: they would confound class with rate. The 150 rule was written before the table above
  and is not changed after seeing it.
- **Consequence, to report with every result:** the cost units describe the low-rate regime. At higher
  load `light` and `io` cost less CPU per request, so `cpu`'s relative cost is larger than the unit says.
- **Rate check:** `light`, `io` and `e04` at 1,000 requests/s, 3 blocks, same acceptance rules. Report
  (a) `cpu` at 150 / `light` at 1,000, (b) `io` / `light` at 1,000, and (c) the `cpu` CPU time implied by
  the mixed runs: (cores_e04 - background - 700*k_light - 100*k_io) / 200, with k from the 1,000 runs.
- **Generator bottleneck:** `light` at 12,300 requests/s with 200, 400 and 800 VUs, one run each. If
  drops disappear with more VUs, the VU pool was the limit. Diagnostic only.

## 6. Values that depend on cost units
| Value | Depends on cost? | Action |
|---|---|---|
| `halb.cost_units` | yes | from this method |
| `halb.capacity_units` | yes | plan section 4 (Little's law at the last step below the knee) with the new costs and the knee climb's per-class rates and latencies |
| Pool capacity, reference latencies, `lrt` factor, E05 load | no | unchanged |

Capacities computed with different cost definitions are never combined.
**Tooling:** after the runs, `values()` in `experiments/analysis/pb24.py` takes costs from the
`pb24-cpucost-*` runs, no longer requires or uses the three cost climbs, and has tests for both.
**E05** uses one-worker E04 climbs. Each is accepted only if **every failing run of its final step**
has worker CPU at or above 0.95 of its limit and generator CPU peak within its limit; otherwise that
rate is a lower bound and E05 is investigated separately.
