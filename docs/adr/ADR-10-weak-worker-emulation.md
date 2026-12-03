# ADR-10: how E05 makes one worker weak

**Status:** accepted by the owner on 2026-12-01: option A (EV-94).
Recorded in EV-31 (finding), EV-32 (decision to run the pilot) and EV-93 (pilot results).

## Context

Blueprint §06, E05 (the H1 test): one worker limited with `docker --cpus` to half the CPU of the
others, all on pinned cores. `--cpus` is a CFS quota over a 100 ms period: a single busy thread at
0.5 CPU runs about 50 ms and then waits for the next period. That adds stalls that come from the
emulation, not from the routing policy under test.

Go 1.27.4 sets a default `GOMAXPROCS` of at least 2 for a CFS limit below 2, unless the CPU count or
affinity mask is below 2 (`runtime/debug.go`). Measured on the lab: 8 without a limit, 2 with
`--cpus 0.5` and no pinning.

## Options to compare

| Option | Weak worker setting | Known limit |
|---|---|---|
| A (blueprint) | `--cpus 0.5` (100 ms period) | Long throttle stalls |
| B | `--cpu-period` 10 ms, `--cpu-quota` 5 ms | Shorter, more frequent stalls; still throttling |
| C | doubled `cpu_rounds` in that worker's config | Slows only the `cpu` class; `light` and `io` stay full speed |

## What the pilot records, per option

Same pinned lab and same seeded load: P50, P95, P99; the weak worker's sustainable rate relative to
an unweakened worker; `go_sched_gomaxprocs_threads` from `/metrics`; throttling counts
(`throttled_periods`, `throttled_time` from the Docker stats API, which works with the shell-less
image). Warm-up, run size and validity follow NFR-02 and NFR-01.

## Pilot results (EV-93)

Pilot data only. Latency: through the proxy, Round Robin, 1050 requests/s, median of 3 runs, all
request classes together. GOMAXPROCS was 1 on every worker in every run (one pinned CPU each).

| Setup | Sustainable rate, requests/s (ratio) | P50 / P95 / P99 ms | Weak worker throttled periods at 1050 | P99 ms at 600 / 700, direct (1 run each) |
|---|---|---|---|---|
| none | 1400 (1.00) | 0.228 / 21.124 / 22.931 | no quota | 23.8 / 24.0 |
| A | 700 (0.50) | 0.228 / 21.126 / 22.933 | 0 of 600 | 24.8 / 63.6 |
| B | 700 (0.50) | 0.229 / 21.143 / 23.020 | 523–559 of about 5000 | 49.7 / 84.8 |
| C | 800 (0.57) | 0.254 / 21.249 / 24.127 | no quota | 37.0 / 58.9 |

Limits are listed in EV-93. At 1050 requests/s method A did not throttle at all.

## Decision

**Option A, `--cpus 0.5`**, picked by the owner from the pilot table (EV-94). The rule was: the
option closest to half capacity with the smallest latency effect that the throttling itself causes.

- Ratio 0.50, tied with B; C measured 0.57.
- Lower P99 than B in the single direct runs at 600 and 700 requests/s and in the latency runs.
- It is the blueprint's method, so the E05 wording is unchanged.

Consequences:

- At 1050 requests/s through the proxy A did not throttle, and its all-class latency matched the
  unweakened setup. The E05 load level is open (OQ-73).
- Near its capacity A's stalls are longer than B's: average throttled time per throttled period at
  700 requests/s direct was 19.7 ms for A and 4.7 ms for B.

No H1 evaluation data was used for the choice (NFR-04).

## Later
2026-12-03: the owner had the files for methods B and C removed (`deploy/weak-b.yaml`,
`deploy/weak-c.yaml`, `config/worker.weak-c.json`; EV-140). The results above stay; git history has
the files.
