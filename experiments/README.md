# Pilot Runs

## What a pilot run is
A pilot run executes a warm-up phase (30–60 s) followed by a measurement phase. The warm-up phase is excluded from measurement, and the measurement phase requires at least 10,000 successful requests after warm-up (NFR-02).

## Before a run
- Docker Desktop resources must be fixed at 8 CPUs and 8 GiB RAM and not changed between runs.
- Close heavy applications.
- The run recreates the lab, so a running lab is stopped.

## CPU layout
CPU layout on 8 Docker CPUs (`deploy/compose.yaml`, project `cloudadapt`, NFR-06, blueprint section 06):

| Service | CPUs | Notes |
|---|---|---|
| `k6` | 0,1 | Load generator |
| `proxy` | 2 | Reverse proxy |
| `worker1` | 3 | Backend worker 1 |
| `worker2` | 4 | Backend worker 2 |
| `worker3` | 5 | Backend worker 3 |
| (unused) | 6,7 | Unused (monitoring comes later) |

## Procedure
Run the pilot script:
```sh
RATE=200 DURATION=60s VUS=50 experiments/pilot.sh <name>
```

- `<name>` matches `[a-z0-9][a-z0-9-]*`.
- `RATE`, `DURATION`, and `VUS` are required.
- `WARMUP` defaults to `30s` and must be a whole number of seconds written `<n>s` from 30s to 60s (NFR-02).
- `POLICY` defaults to `rr`.
- `SEED` defaults to `1`.

### Outputs
- `results/raw/<name>-env.json`: records Docker CPU and memory, each container's applied cpuset, the load settings, and the k6 exit code.
- `results/raw/<name>-summary.json`: k6 summary export.

Files are never overwritten, so use a new name per run. Exit 99 means too few successful requests (< 10,000 in measurement).

## How to read results
- Only `{scenario:measure}` metrics and `measured_successful_requests` exclude warm-up.
- The other metrics include warm-up.

## Not checked yet
- Generator CPU <= 80% and dropped iterations <= 1% (NFR-01) and the CSV run record come with PB-17.
- Read the measured dropped count (`dropped_iterations{scenario:measure}`) by hand until then.
- Make no performance claim.
