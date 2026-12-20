# Pilot Runs

## What a pilot run is
A pilot run executes a warm-up phase (30–60 s) followed by a measurement phase. The warm-up phase is excluded from measurement, and the measurement phase requires at least 10,000 successful requests after warm-up (NFR-02).

## Before a run
- The host needs Docker, Go, Rust, and git.
- Docker Desktop resources must be fixed at 8 CPUs and 8 GiB RAM and not changed between runs.
- Close heavy applications.
- The run recreates the lab, so a running lab is stopped.
- Close the lab page (`make ui`), then run `make lab-down` if you started the lab with `make lab`.
- Lab commands, pilots, campaigns, and the integration test share one per-user lock
  across checkouts. If a command reports a holder, wait for it to exit and retry.
  Direct `docker compose` commands and older checkouts bypass the lock.

## CPU layout
CPU layout on 8 Docker CPUs (`deploy/compose.yaml`, project `cloudadapt`, NFR-06, blueprint section 06):

| Service | CPUs | Notes |
|---|---|---|
| `k6` | 0,1 | Load generator |
| `proxy` | 2 | Reverse proxy |
| `worker1` | 3 | Backend worker 1 |
| `worker2` | 4 | Backend worker 2 |
| `worker3` | 5 | Backend worker 3 |
| `prometheus`, `grafana` | 6,7 | Monitoring, only with `make lab`; not part of a run |

## Procedure
Run the pilot script:
```sh
RATE=200 DURATION=60s VUS=50 experiments/pilot.sh <name>
```

- `<name>` is the `run_id` and matches `[a-z0-9][a-z0-9-]*`.
- `RATE`, `DURATION`, and `VUS` are required.
- `WARMUP` defaults to `30s` and must be a whole number of seconds written `<n>s` from 30s to 60s (NFR-02).
- `POLICY` defaults to `rr`.
- `SEED` defaults to `1`.
- `MIX` defaults to `light`. Use `cpu` or `io` for a single class, or `e04` for the seeded three-class mix.
- `SCENARIO` defaults to `pilot`; it must match `^[A-Za-z0-9][A-Za-z0-9._-]*$` and must not be `unavailable` or `not_applicable` (else exit 2).
- `PROXY_CONFIG` defaults to `config/proxy.compose.json`. `WORKER_CONFIG` defaults to `config/worker.json` and applies to all three workers. Both paths must identify existing repository-relative files under `config/`, including after symlink resolution. Compose mounts them read-only and the pilot hashes their contents.
- `HIGH_RATE` is optional (E03, PB-26): a positive integer above `RATE`, in requests/s. Empty counts as unset. Only with `SCENARIO=E03` (exit 2 otherwise, so an exported `HIGH_RATE` cannot turn another campaign into spikes). With it, the measured phase is a spike: `RATE` for 60 s, `HIGH_RATE` for 60 s, `RATE` for 60 s, joined by 1 s linear ramps (k6 cannot step instantly), and `DURATION` must be `180s`. The warm-up stays at `RATE`. `env.json` gets `load.high_rate_per_s`; without `HIGH_RATE` nothing changes.
- `FAULTS` defaults to empty. Set it to comma-separated `worker<1|2|3>:<on>:<off>` windows. Use non-negative decimal seconds below `DURATION`, `start` to activate after the lab is ready and before k6 starts, or `end` to deactivate after measurement. Each off time must follow its on time, and windows on the same worker cannot overlap. Each named service must match one backend URL in the proxy config. The pilot validates the paths and schedule before starting Docker.

`RESULTS` defaults to `results/raw`; set `RESULTS=results/pilot` to keep a pilot run,
its k6 summary, and `runs.csv` in the pilot-only results area. The shared lab lock
remains at `results/raw/.pilot-lock` for either location.

For the preliminary load climb, run `experiments/climb.sh <prefix> <three|two>`.
It increases the offered rate by 100 requests/s, stops on the first step that fails
the printed validity, 10,000-success, or 99%-success criterion, and writes each
step plus the sustainable rate to `results/pilot/<prefix>-climb.log`. `three` uses
the three-worker config; `two` sends traffic only to worker1 and worker2. These
preliminary results stay under `results/pilot/` and are not evaluation data.

This sample enables passive health and activates the worker error profile from measured second 10 through second 30.

```sh
RATE=200 DURATION=60s VUS=50 PROXY_CONFIG=config/proxy.passive-sample.json \
  WORKER_CONFIG=config/worker.fault-sample.json FAULTS=worker1:10:30 experiments/pilot.sh <name>
```

The sample passive settings are one pilot candidate. The worker config can also specify a fixed `slowdown` with `delay_ms`, or a burst with `error_count` in the `error` profile. The lab sends ALRM to activate and VTALRM to deactivate. It clears any active window before capturing logs, including after an interrupt.

- The script holds the lock directory `results/raw/.pilot-lock` while it runs; if a run was killed hard (SIGKILL) and the directory remains, check that no pilot is running, then remove it with `rmdir results/raw/.pilot-lock`.
- Never overwrite: if `results/raw/<name>/` exists, or `results/runs.csv` already has that `run_id`, the script exits 2 before Docker is called. A name is used once.

### Fixed-seed benchmark

Run all six policies once, sequentially, with the same deterministic k6 request sequence:

```sh
RATE=1050 DURATION=60s VUS=50 SEED=1 experiments/benchmark.sh <prefix>
```

The runner fixes `MIX=e04`, `TARGET=http://proxy:8080`, `WEAK=none`, and `WARMUP=30s`, and defaults `SCENARIO` to `benchmark`. This keeps every run on the proxy with equal workers and a 30-second warm-up, regardless of inherited shell values. It shuffles `rr`, `wrr`, `lr`, `lrt`, `p2c`, and `halb` from `SEED`, prints the order before the first run, and names each run `<prefix>-<policy>`. Each pilot recreates the lab, resetting worker state. It continues after failed or invalid runs, then exits non-zero with the failed policies; interrupt statuses 129, 130, and 143 stop the benchmark.

`PILOT_COMMAND` optionally overrides the pilot executable for runner tests.

### If the campaign stops
- Resume with the same `rust/target/release/pb50 run <stage> --prefix <prefix>` command; valid runs are skipped.
- An interrupted or crashed attempt counts as the invalid attempt. If the same run fails a second time, the driver stops and the owner decides what to do.
- Check for a leftover `results/raw/.pilot-lock` and lab containers before resuming.
- Do not commit changes or switch branches in the worktree during a campaign.
- Keep the laptop lid open and the machine connected to AC power.

### Outputs
Outputs are saved to a run folder and appended to a summary table (NFR-03, AC-17):

- Folder `results/raw/<name>/` (replaces flat `results/raw/<name>-*.json` for new runs; existing `pb13-*.json` and `pb16-*.json` stay in place):
  - `env.json`: the PB-16 environment record plus `git_commit`, `config_hash`, `scenario`, and per-container `nano_cpus`, `cpu_quota`, and `cpu_period` (from `docker inspect`). `started_at` and `ended_at` bracket k6, including warm-up.
    The `load` object always records `faults`, `proxy_config`, and `worker_config` as strings so the pilot's inputs can be reused.
  - `summary.json`: k6 `--summary-export` (raw k6 output).
  - `k6.log`: the full k6 console output (raw k6 output), still shown on the terminal.
  - `k6_cpu.log`: one k6 CPU sample per line, percent as `docker stats` prints it (100 = one CPU), measured phase only.
  - `k6_cpu.log.times`: one UTC timestamp per k6 CPU sample.
  - `services.log`: `docker compose logs --no-color --timestamps` of proxy and the three workers before teardown (the event log).
  - `events.jsonl`: run boundaries and observed workload faults merged by time with proxy health events in sequence order, including with passive health off and `FAULTS` empty.
  - `checks.json`: `generator_cpu_samples`, `generator_cpu_mean_pct`, `generator_cpu_peak_pct`, `generator_cpu_limit_pct`, `dropped_share`, `fallback_rate`, `fallback_flag`, `run_valid`, and `invalid_reasons` (list); unmeasured values are `unavailable`.
    `class_latency` has count, mean, P50, P95, and P99 in milliseconds for successful measured requests of each class. `worker_cpu_cores` averages each worker's CPU usage between measured-phase Docker stats snapshots.
  - `fallback.json` for HALB runs targeting the proxy: start and end measured-phase snapshots of routing decisions and fallback choices.
- Table `results/runs.csv`: header has exactly these 25 fields in this order, one row appended per run in which k6 was started (including failed and signal-interrupted runs; a failure before k6 starts writes no row):
  `run_id,utc_start,location,scenario,seed,policy,ingress,cpu_limits,offered_rps,attempts,successes,dropped,p50_ms,p95_ms,p99_ms,cpu_sd,fallback_rate,credits_min,detection_s,repair_s,cost_usd,run_valid,invalid_reason,git_commit,config_hash`

### Event lines

Every line has `event` and `time` (UTC RFC3339Nano). The pilot records `run_start` when it observes k6's measured-phase marker and `run_end` at the end of that measured window or at interruption. The file includes readiness before measurement and faults cleared after measurement.

- `fault_injected` and `fault_cleared` use the worker's signal receipt as `time`, with the proxy's configured `backend` name, the scheduled UTC `requested_time`, and signed `difference_ms` (receipt minus requested time). This difference includes the worker-to-host clock offset and can be negative. `fault_cleared` includes `received` and `failed` counts from the active window. `fault_burst_used_up` has `backend` and the time the last burst request was failed. An exhausted burst stays active until VTALRM.
- Proxy events carry a strictly increasing `seq` shared by readiness and passive health events. It records decision order even when log writes arrive out of order or the wall clock moves backwards. The merge preserves the original `time` and places each proxy event at or after the previous proxy event's position. Events also carry `since_start_ms` and `cause`, and include `backend`, `generation`, and `outcome` when applicable. `ejected` and `streak_reset` include the uncapped run length in `failures`. `half_open` includes `cooldown_end`. `readiness_changed` includes `ready`. A failed recovery probe emits `probe_result`, and a successful probe also emits `closed`.

| Proxy events | Cause tokens |
|---|---|
| `ejected`, `ejection_blocked`, `probe_result`, `closed`, `streak_reset` | `upstream_status`, `transport_failure`, `request_body`, `response_body`, `response_write`, `deadline`, `client_cancel`, `incomplete_response`, `no_upstream_contact` according to the outcome |
| `half_open`, `probe_start` | `cooldown_elapsed`, `recovery_reserved`, respectively |
| `outcome_ignored` | `stale_generation`, `fail_open` |
| `fail_open_start`, `fail_open_end` | `none_closed` for the start, `closed_available` or `none_ready` for the end. A recovery reservation leaves the interval as it was. |
| `readiness_changed` | `probe_success`, `probe_failure` |

The outcome values are `success`, `backend_failure`, `client`, and `ambiguous`. A `probe_result` without upstream contact has outcome `rejected`.

## When a run is valid
The `run_valid` (`true` or `false`) and `invalid_reason` columns decide whether a run is valid (NFR-01, AC-18):
- When valid, `run_valid` is `true` and `invalid_reason` is `not_applicable`.
- When invalid, `run_valid` is `false` and `invalid_reason` joins all distinct reasons with `; `, naming the measured value where there is one:
  - Generator CPU: ANY sample > 80% of k6's CPUs, limit = 80 * number of CPUs in k6's applied cpuset (160 for "0,1"; exactly 160 is valid) (NFR-01).
  - No generator CPU sample at all (not measured).
  - CPU sampling failed while measuring, even if earlier samples were captured.
  - A measured-phase CPU sample gap exceeds 10 seconds, including from measurement start to the first sample and from the last sample to measurement end.
  - The Mac entered sleep while k6 ran, or the `pmset -g log` check failed. The pilot holds a `caffeinate` assertion through cleanup.
  - Dropped share: `dropped / (attempts + dropped) > 0.01` (exactly 1% is valid; compared with integers) (NFR-01).
  - k6 exit code not 0 (includes exit 99 when fewer than 10,000 successful requests were recorded in measurement).
  - Lab check failed (the PB-16 checks: a service not running, a container missing, an empty cpuset).
  - HALB fallback telemetry missing, unreadable, incomplete, decreased, or with zero routing decisions. A measured `fallback_flag` above 5% does not make a run invalid.
  - k6 summary missing, unreadable, or lacking a needed metric (its values are `unavailable`).
  - The measured phase never started (`attempts`, `successes`, `dropped`, the latency percentiles, and `dropped_share` are `unavailable`).
  - Run capture failed, or `k6.log` or `services.log` is missing or empty.
  - Event capture failed, the measured phase boundaries are missing, or `events.jsonl` could not be assembled or written.
  - Every planned fault window requires matching requests, successful signal commands, and worker state changes in order. Any failure, or any worker activate or deactivate line that no request accounts for (also one with `changed=false`), invalidates the run. The host journal records each command's return time as `sent_time`. Fault schedule validation uses host timestamps only. A `start` activation must return before `run_start`, numeric activations and clears must return at or after their scheduled time and within measurement, and an `end` clear must return after `run_end`. A planned time after `run_end` invalidates the run.
  - The proxy log contains no `readiness_changed` event.
  - Uncommitted changes in run inputs (`cmd`, `internal`, `config`, `deploy`, `experiments`, `rust`, `go.mod`, `go.sum`).
  - Interrupted: SIGINT, SIGTERM, or SIGHUP while k6 was running (the script still records the row, tears down the lab, and exits 130, 143, or 129).
    A Ctrl-C after the load test has stopped but before the `docker compose run` command has exited still counts as an interrupt: the run is marked invalid although its measurement is complete. Rerun it under a new name.

Script exit status:
- k6's exit code if k6 failed (e.g. 99);
- The signal code if interrupted (130 for SIGINT, 143 for SIGTERM, 129 for SIGHUP);
- Otherwise 0 only if `run_valid` is `true`, else 1;
- If writing the record itself fails: non-zero, error message printed, raw files kept.

## How to read results
- Read results from `results/runs.csv`.
- No field is ever empty (AC-17). A value that should exist but could not be measured is `unavailable`; a measured zero is `0`. A field with no meaning for the run is `not_applicable`.
- Field values in `results/runs.csv`:
  - `run_id`: `<name>`
  - `utc_start`: `started_at` from `env.json` (UTC RFC 3339)
  - `location`: `local`
  - `scenario`: `SCENARIO`
  - `seed`, `policy`: from load settings
  - `ingress`: `not_applicable`
  - `cpu_limits`: for proxy, worker1, worker2, worker3, k6 in that order, joined by `;`, each `<service>=cpuset:<cpuset>` plus `,cpus:<n>` if nano_cpus>0 (n = nano_cpus/1e9) and `,quota:<q>/<period>` if cpu_quota>0; `unavailable` if any container could not be inspected
  - `offered_rps`: `RATE`
  - `attempts`: `http_reqs{scenario:measure}.count`
  - `successes`: `measured_successful_requests.count`
  - `dropped`: `dropped_iterations{scenario:measure}.count`
  - `p50_ms`, `p95_ms`, `p99_ms`: p(50), p(95), p(99) of k6 Trend `measured_success_duration` (status-200 requests of measure scenario only), copied without rounding; `unavailable` when `successes` is 0
  - `cpu_sd`: `unavailable`
  - `fallback_rate`: for HALB runs targeting the proxy, fallback counter delta divided by the summed `proxy_routing_decisions_total{policy="halb"}` delta across backends; `0` is a measured zero. `fallback_flag` in `checks.json` is true only above 5%, using integer comparison. Missing or invalid telemetry makes the run invalid and the rate `unavailable`. Other policies and worker targets use `not_applicable`.
  - `credits_min`, `detection_s`, `repair_s`, `cost_usd`: `not_applicable`
  - `run_valid`: `true` or `false`
  - `invalid_reason`: `not_applicable` when valid, else reasons joined by `; `
  - `git_commit`, `config_hash`: see Provenance below
- Notes about the k6 summary export (`results/raw/<name>/summary.json`):
  - Only `{scenario:measure}` metrics and `measured_successful_requests` exclude warm-up. The other metrics include warm-up.
  - The `rate` field of a `{scenario:measure}` metric is its count divided by the WHOLE run including warm-up, so it must not be used. Achieved rate = measured count / DURATION in seconds. Offered rate is `RATE`.
  - In the summary export, a threshold value of `false` means the threshold was NOT crossed (passed); `true` means it was crossed (failed).
  - In `http_req_failed{scenario:measure}`, `value` is the failed share; `passes` counts failed requests and `fails` counts requests that did not fail.

## Provenance
- `git_commit`: full `git rev-parse HEAD`, taken before images are built. Carries suffix `-dirty` if `git status --porcelain --untracked-files=all -- cmd internal config deploy experiments rust ':(exclude)rust/target' go.mod go.sum` prints anything.
- `config_hash`: lower-case hex SHA-256 of canonical JSON of `{"proxy": PROXY_CONFIG contents, "worker": WORKER_CONFIG contents}` (decoded preserving number text, re-encoded compact with sorted keys; trailing data is an error), taken before images are built. Policy, seed, scenario, rate, and CPU limits are not hashed (AC-18).

## Weak-worker pilot (PB-47)
The weak-worker pilot compared three methods for making worker1 weak under controlled load. The owner picked method A (ADR-10); methods B and C were removed on 2026-12-03 (EV-140):
- Environment variables:
  - `TARGET`: target base URL (default `http://proxy:8080`; also `http://worker1:8080`, `http://worker2:8080`, or `http://worker3:8080`; other values exit 2 before Docker is called).
  - `WEAK`: weak-worker method (default `none` or `a`; other values exit 2). Setting `a` applies `deploy/weak-a.yaml` after `deploy/compose.yaml` to weaken `worker1`.
  - `MIX`: workload mix (default `light`, or `e04`; other values exit 2). `light` requests `GET /light` only; `e04` requests 70% `/light`, 20% `/cpu`, and 10% `/io`, where iteration class depends deterministically on `SEED` and iteration index.
  - With `MIX=e04`, `SEED` defaults to `1` when unset. A supplied seed must be `0` or a positive decimal integer without leading zeros. Invalid seeds exit 2 before Docker is called.
- Weakening method:
  - Method A (`deploy/weak-a.yaml`): limits `worker1` with `cpus: 0.5`.
- Outputs:
  - `env.json` records the selected target, weakening method, and workload mix in `load.target`, `load.weak`, and `load.mix`.
  - Each run also writes `workers.json` in `results/raw/<name>/`, recording `GOMAXPROCS` and measured-phase throttling per worker as `throttled_periods` and `throttled_time` (nanoseconds). Zero throttled periods is normal for a worker with no CFS quota.

## Not checked yet
- `cpu_sd` is not measured yet (`unavailable` in `runs.csv`, pending backend CPU telemetry).
- Make no performance claim.

## PB-25 evaluation runs (E01 and E02)

`rust/target/release/pb25 run <prefix> [--block N ...] [--dry-run]`
runs the 98 runs fixed in EV-229 through `pilot.sh`, into `results/raw` and
`results/runs.csv`. `--dry-run` prints the commands and touches nothing. Policy
order is shuffled per (block, rate) with the seed string `pb25-<block>-<rate>`;
a run's `SEED` is its block number. It needs Docker at 8 CPUs and 8 GiB and clean
run inputs. It refuses any planned name already used, inherited shell or Docker
settings (`BASH_ENV`, `ENV`, `SHELLOPTS`, `BASHOPTS`, `BASH_FUNC_*`,
`DOCKER_DEFAULT_PLATFORM`) and a run whose `env.json` does not record 8 CPUs and
8 GiB; `--dry-run` applies the same refusals. A campaign that stops is not
resumed and its partial results stay. A whole block is rerun with `--block` and
a new prefix only under amendment section E (measurement invalid), and the
owner decides. Analysis groups by run-name prefix, scenario, policy and seed,
so a rerun block must not be pooled with the stopped one. Invalid runs are
kept, listed at the end with their reasons, and give exit status 1.

Every run uses `MIX=light`, `WEAK=none`, 200 VUs, a 30 s warm-up, 60 s measured,
`MIN_SUCCESS=10000` and no faults, and sets each of these itself. Policies:
`rr`, `wrr`, `lr`, `lrt`, `p2c`, `halb`, `lrt-decay`. Config:
`config/frozen/proxy.json`, and `proxy-lrt-decay.json` for `lrt-decay`. Rates
(requests/s): blocks 1 to 3 run 3,100, 6,200, 9,300 and 12,400; blocks 4 and 5
run 6,200 only. 6,200 is `E01`, the others `E02`. E02 shows the limit of the
test setup, not of the workers (OQ-125).

## PB-26 evaluation runs (E03 and E04)

`rust/target/release/pb26 run <prefix> [--block N ...] [--dry-run]`
runs the 70 runs fixed in EV-240 the way `pb25` runs E01 and E02: same lab lock,
refusals, Docker check, frozen configs, policies and exit status (it reuses
`pb25`). Blocks 1 to 5 each run E03 then E04, every policy once, in an order
shuffled with the seed string `pb26-<e03|e04>-<block>`. Every run has `SEED=1`
(the E04 request-mix seed; E03 sends only `/light`), equal workers, 200 VUs, a 30 s
warm-up, `MIN_SUCCESS=10000` and `RESULTS=results/raw`.

| Scenario | Name | `MIX` | `RATE` | `HIGH_RATE` | `DURATION` |
|---|---|---|---|---|---|
| `E03` | `<prefix>-e03-2480-5580-<policy>-b<block>` | `light` | 2,480 | 5,580 | 180 s |
| `E04` | `<prefix>-e04-2400-<policy>-b<block>` | `e04` | 2,400 | none | 60 s |

`E03` steps, by seconds since `measure` starts: `low1` [0, 60), `high` [60, 120),
`low2` [120, 180). The run validity rule is the usual one, per run; there is no
per-step threshold. `pb26` also checks that `env.json` records `high_rate_per_s`
as planned (and none for E04).

`rust/target/release/pb26 report <prefix>... [--headline PREFIX:B,B ...] [--results DIR]`
reads the finished runs and writes nothing (exit 1 on a record problem, an order
mismatch or an empty prefix). It prints the PB-25 sections and, for every E03 run, a
per-step table: attempts, successes, failures (attempts minus successes), success
p50, p95 and p99, and a derived dropped share. k6 cannot tag dropped iterations by
step, so that share is (planned arrivals in the window - attempts in the window) /
planned arrivals, with the arrivals integrated from the stages (ramps included).
A negative value means k6 started more requests than planned. Labels of invalid
runs are `measurement invalid` (generator CPU above its limit), `not sustained`
(dropped share above 1% with only load reasons) and `other`; `testbed limit` is not
used. Medians and paired differences are PB-30.

## PB-27 evaluation runs (E05 unequal capacity, H1)

`rust/target/release/pb27 run <prefix> [--block N ...] [--passive-off] [--dry-run]`
runs the 35 runs fixed in EV-243 the way `pb25` runs E01 and E02 (same lab lock,
refusals, Docker check and exit status; it reuses `pb25`). Every run: `SCENARIO=E05`,
`MIX=e04`, `RATE=2940` (0.7 x (2 x 1,700 + 800), OQ-73), `WEAK=a` (worker1 at `--cpus 0.5`),
`DURATION=60s`, 30 s warm-up, 200 VUs, `SEED=1`. Name `<prefix>-e05-2940-<policy>-b<block>`;
blocks 1 to 5 each run the seven policies once, in an order shuffled with the seed string
`pb27-<block>`. Config: `config/frozen/proxy-weak-a.json` (passive health on), and
`config/frozen/proxy-lrt-decay.json` for `lrt-decay`.

`--passive-off` plans only HALB and Least Requests, config
`config/frozen/proxy-weak-a-passive-off.json`, names `<prefix>-e05-2940-<policy>-off-b<block>`
(shuffle seed `pb27-off-<block>`). Make them only when the report shows an `ejected` event
in a HALB or Least Requests primary run (AC-29, EV-67), with the same prefix. Run `report` first:
`run --passive-off` does not check for an ejection or for the primary runs itself.

`rust/target/release/pb27 report <prefix>... [--results DIR]` reads the
finished runs and writes nothing (exit 1 on a record problem or an order mismatch). It
prints the PB-25 style sections, the `ejected` and `ejection_blocked` count of every run
(and a record problem for a run without a complete `events.jsonl`, NFR-28), and, per
block where HALB and Least Requests are both valid, the paired P95 difference
(HALB minus Least Requests, in percent of Least Requests) and the success-rate difference
in percentage points, also per request class, with their medians and the H1 criteria. The
matched passive-off runs get their own table when their folders exist. Final analysis is
PB-30; limits are listed at the end of the report.

## PB-50 passive-health selection

The planner owns screening and selection run order; do not start either campaign until the planner asks.
The default results directory is `results/pilot`.

```sh
rust/target/release/pb50 plan screening
caffeinate -i rust/target/release/pb50 run screening
rust/target/release/pb50 score screening
rust/target/release/pb50 plan selection
caffeinate -i rust/target/release/pb50 run selection
rust/target/release/pb50 score selection
```

Use `--prefix <name>`, `--results results/raw`, and `--match <substring>` for a bounded smoke run. The host must be on AC power and its 1-minute load below 6 before every run. Scores refuse to overwrite existing files.

For PF2 under `lrt`, a run with `fault_cleared.received` equal to zero does not trigger an `-x1` repeat or stop the driver. If any setting has that result, the seed's PF2/lrt runs are omitted from F and R, while their X-1..X-4 evidence remains in force. The score JSON and Markdown list the omitted groups and each run's received count, plus the number of seeds counted for PF2/lrt. Other scenarios, including PF2 under `rr` and `lr`, keep the repeat-once-then-stop rule; exposure checks and repeats run at the end of each scenario/seed block.

## PB-51 latency baseline (lrt-decay)

The pilot checks the setup and measures the herd on expiry with seeds 301–305.
Evaluation uses a separate set of seeds, 401–405, to decide whether to include
`lrt-decay` as a latency baseline. Each stage pairs `lrt-decay` and `lrt` for PF4
and PF6, for 20 runs per stage and 40 of the 60-run budget (NFR-04). Each invalid
run can be retried once. Those retries are outside the budget and can add up to
20 attempts per stage. The default results directory is `results/pilot`.

```sh
rust/target/release/pb51 plan pilot
caffeinate -i rust/target/release/pb51 run pilot
rust/target/release/pb51 score pilot
rust/target/release/pb51 plan evaluation
caffeinate -i rust/target/release/pb51 run evaluation
rust/target/release/pb51 score evaluation
```

Keep the host on AC power, its 1-minute load below 6, and its lid open. Run with
`caffeinate -i` to prevent idle sleep.

- **PF4, criterion 2 (EV-168).** Worker1 receives a 200 ms slowdown, below the
  10,000 ms response header timeout and the 15,000 ms forward deadline (AC-48).
  On every seed, worker1 must receive at least 10% of assignments with `lrt-decay`
  and below 10% with `lrt` in the 30 seconds after `fault_cleared`, including
  both endpoints.
- **PF6, criterion 3 (EV-168, EV-171).** With no fault, use k6 P95 for measured
  successful requests. For each seed, compute `delta = P95(lrt-decay) - P95(lrt)`
  and `T = max(0.05 × P95(lrt), 0.1 ms)`. All five P95 pairs are required, and the
  owner-approved check passes when `median(delta - T) <= 0`.

The score also reports worker1 and total assignment counts in the recovery and
fault windows, the PF4 dropped share from `checks.json`, and each PF6 pair's P99
and mean from `measured_success_duration`. The fault window includes injection
and ends just before clearance. `PF6 every seed within T` lists all five seeds
on yes, or the seeds that exceed T or lack a pair on no. These diagnostics are
report-only.

Each stage requires one recorded `git_commit` across its selected valid runs and
one `config_hash` per policy and scenario. PF4 and PF6 use different worker
configs, which are part of the hash. Scoring prints the distinct recorded commits
and hashes. A metadata mismatch produces a warning in the pilot, and the pilot
prints no inclusion decision. Evaluation prints `DO NOT INCLUDE` with reasons on
failure. When criteria 2 and 3 hold, it reports the remaining criterion at the
recorded commit.

```text
CRITERIA 2 AND 3 HOLD: include only if go test ./internal/router/... -run 'TestLRTLimitation|TestLRTVariant' passes at commit <short commit>
```

After an idle sample expires, requests can herd onto that backend until a new
sample arrives. With passive health off, as in the lab configs, a failing-only
backend produces no new sample and takes every pick after its old sample expires.
Plain `lrt` keeps a previously measured slower sample. PB-52 failure scenarios
PF1, PF2 and PF5 must enable passive health with `lrt-decay` or report this
effect. An unscorable valid run stays in place and is re-run under a new name.

## PB-52 integrated passive-health validation

The integrated pilot plans 45 runs on seed 501 with passive health set to
`f5-c2000`. All seven policies run PF1, PF2 and PF6. Six also run PF3a and the
three PF3b sizes. The default results directory is `results/pilot`.

```sh
rust/target/release/pb52 plan integrated
caffeinate -i rust/target/release/pb52 run integrated
rust/target/release/pb52 score integrated
```

Keep the host on AC power and its 1-minute load below 6. Make no commits
during the stage. The runner
retries an invalid attempt once and stops for an owner decision if the retry
is invalid. An unexposed run is repeated once. If exposure is still insufficient,
the runner records it and continues.

The JSON and Markdown scores record per-policy verdicts, run IDs, X-1 through
X-4 evidence, event files and configuration provenance. If any policy fails or
has incomplete evidence, the results go to the owner and the freeze waits.
The runner and scorer retain invalid attempts even with unreadable run data,
require `git_commit` and `config_hash` on every valid attempt, and the scorer
requires exactly one commit across valid attempts and consistent hashes per
proxy and worker config pair for an overall `PASS`.
The scorer also requires `load.target` to be `http://proxy:8080` and `load.weak`
to be `none` on valid attempts.

## PB-24 calibration

Analyze the archived campaign from the repository root.

```sh
rust/target/release/pb24 values --prefix pb24 --stage-prefix lrt=pb24r1000
```

Preview the collection stages with
`rust/target/release/pb24 run all --dry-run`. Climb attempts and the
sweep rate depend on earlier results. Collect runs on one commit with clean
run inputs in `cmd/`, `internal/`,
`config/`, `deploy/`, `experiments/`, `rust/`, `go.mod`, and `go.sum`. Keep the Mac on AC
power with the lid open. The driver waits for a 1-minute load below 6 before
each pilot. The pilot exits 2 before lab setup if monitoring is running or its
status is unknown. Keep one `caffeinate -is` assertion across the campaign,
including waits between pilots and stages.

The archived campaign used the `cost` and `rate-check` stages of
[`pb24-cost-runs`](../rust/src/pb24_research.rs)
at the reviewed commit `3b067b7`. For a fresh sweep, `run lrt` uses 200 VUs at 25% of the
sustainable E04 pool rate, rounded down (1,000 requests/s for the campaign).
Idle and reference use 50 VUs. The earlier `pb24-lrt-*` and
`pb24v200-lrt-*` sweeps were rejected.

CPU costs measure CPU seconds per successful request at 150 requests/s,
relative to light, after subtracting the idle workers' background CPU.
`values` rechecks the load parameters, record identity, success counts,
throttling, and CPU readings. It uses the first accepted attempt in each
class and block, requires all five blocks, and rounds the median block ratio
half up with a minimum of 1. Use `--stage-prefix cpucost=PREFIX` to select a
complete rerun. The old per-class climbs remain archived. If records for
`PREFIX-cpurate-*` are present, the output includes the diagnostic
comparisons at 1,000 requests/s. At higher load, light and I/O use less CPU
per request, increasing the relative cost of CPU requests.

PB-24 climbs test 100, 1100, 2100 requests/s and so on until a step fails.
If the first step fails, there is no sustainable rate. Otherwise, resume at
the last passing rate plus 100 and climb in steps of 100 until a step fails or
the failed coarse rate would be reached. At either spacing, a first-attempt
failure triggers both retries and the step needs two passes out of three.
The highest passing rate is the last step below the knee. The lowest failing
rate is the final step for knee, host network, non-load and lower-bound checks.

Use a fresh prefix for a campaign. The driver refuses existing run names. Any
non-load invalid reason or host network error in the final step requires a
new climb name. To retry one climb on the campaign's commit, give the
command from the stage's `--dry-run` preview a fresh prefix and pass it to
`values`.

```sh
experiments/climb.sh pb24-retry-worker-weak pb24 --mix e04 --target worker1 --weak a \
  --vus 200 --proxy-config config/pb50/proxy-f5-c2000.json
rust/target/release/pb24 values --prefix pb24 --climb-prefix worker-weak=pb24-retry --stage-prefix lrt=pb24r1000
```

If you retry the pool E04 climb, pass its `--climb-prefix pool-e04=…` to
`run lrt` as well. Use `--stage-prefix STAGE=PREFIX` in `run` and `values`
to select a rerun of just `idle`, `reference` or `lrt`. A new idle run
requires a fresh knee climb that records that idle run's ID. For example,
rerun idle and knee and use the existing runs for the remaining stages.

```sh
caffeinate -is rust/target/release/pb24 run idle --stage-prefix idle=pb24-retry
caffeinate -is rust/target/release/pb24 run knee --stage-prefix idle=pb24-retry --climb-prefix knee=pb24-retry
rust/target/release/pb24 values --stage-prefix idle=pb24-retry --climb-prefix knee=pb24-retry --stage-prefix lrt=pb24r1000
```

A final-step generator CPU reading over its limit makes a climb a lower
bound. E05 requires every failing run at the final step to show worker1 at
or above 95% of its CPU limit (0.95 cores unweakened, 0.475 cores weakened)
and generator peak CPU within its limit. If either climb lacks that evidence,
`values` reports the rate as a lower bound and derives no E05 load.
On the knee climb, failing final-step runs with drops still require the
owner's saturation judgment if the run did not exceed the latency knee or
its dropped share exceeded 1%. Use `--saturation pb24-knee=saturated` or
`--saturation pb24-knee=unsaturated`.

Concurrent capacity averages the units from every passing run at the last
step below the knee, then rounds the result. The PB-56
`ignore_request_class` values use those same runs with a cost of 10 for
each class and a shared E04-weighted average of the rounded class reference
latencies. If 0.1 and 0.5 tie for the lowest LRT median P95 ahead of 0.2, use the owner's
`--lrt-tie-choice 0.1` or `--lrt-tie-choice 0.5` with `values`.

### Calibration amendment

Use one fresh prefix for both amendment stages and collect them on the same
clean commit. Preview the commands before collecting.

```sh
rust/target/release/pb24 run amend-capacity --prefix pb24-amend --dry-run
rust/target/release/pb24 run amend-pool --prefix pb24-amend --dry-run
```

Remove `--dry-run` to collect. `amend-capacity` measures worker1 directly at
20 requests/s with 50 VUs, then climbs from 1,100 requests/s with 200 VUs.
Only CPU-class P95 is judged against twice its idle value. A knee requires
a passing step followed by a failing step with at least two valid runs above
that limit. The step below the knee needs three passes, using its original
attempts and any unused `-r2` and `-r3` names. Each of the three capacity
values must be within 20% of their mean. The report rounds that mean half
up using costs of 1, 14, and 1 for light, CPU, and I/O, and gives the capacity
with a cost of 10 for every class. Ask the owner if there is no knee.

`amend-pool` climbs from 4,000 requests/s through the proxy with 200 VUs.
Both climbs advance by 100 requests/s and use the existing two-retry rule
after a first-attempt failure. For the pool, the highest passing rate is
`worker capacity` if every failing run at the final step shows at least
0.95 cores on each worker and generator CPU within its limit. Otherwise it
is a `testbed limit`. E04 offers half the passing rate, rounded down. If
4,000 fails, ask the owner because there is no passing rate.

```sh
rust/target/release/pb24 amend-values --prefix pb24-amend
```

`amend-values` replays both sections from their records and logs. It reports
an entirely absent section as `not collected` and rejects incomplete
collections. The archived command above remains available for the original
campaign. See the [calibration amendment](../docs/research/2026-12-08-pb24-amendment.md).

#### Second capacity attempt

Section F was approved after the first attempt returned no accepted value
(EV-217). Preview the fresh collection and use `--second-attempt` to report it.

```sh
rust/target/release/pb24 run amend-capacity-second --prefix pb24-amend2 --dry-run
rust/target/release/pb24 amend-values --prefix pb24-amend2 --second-attempt
```

Remove `--dry-run` to collect. The idle run ends in `-idle-f` and the
climb uses `-knee-f`. Below a confirmed knee, keep the climb's attempts and
fill the remaining names through `-r5`. All five runs must be valid, record
at least 10,000 successes and reach 99% success. At least four must meet the
CPU P95 limit, and at least four values must fall within 20% of their median.
Report that median and the median with equal class costs, both rounded half up.
The five complete run records are required for replay below a confirmed knee.

The report includes the first attempt's values in run order (25.19, 23.82,
38.50 units). If the second attempt finds no knee or yields no accepted value,
report the frozen capacity of 7 as an unconfirmed declared limit. An accepted
result, no knee, or no accepted value under any prefix blocks further Section F
collection before the idle run. A refused replay permits a fresh prefix.

### Frozen configurations

Evaluation runs use these files in `config/frozen/`, each with `config/worker.json`.
`TestFrozenConfig` fails if any of them changes. `pilot.sh` defaults to the lab
config, which holds early guesses, so set `PROXY_CONFIG` for every evaluation run.

| File | Use |
| ---- | --- |
| `proxy.json` | `rr`, `wrr`, `lr`, `lrt`, `p2c`, `halb` with equal workers. |
| `proxy-weak-a.json` | The same six policies with the weak worker (`WEAK=a`); adds `wrr` weights 8, 17, 17. |
| `proxy-lrt-decay.json` | `lrt-decay`, with or without the weak worker. |
| `proxy-passive-off.json`, `proxy-weak-a-passive-off.json`, `proxy-lrt-decay-passive-off.json` | Matched runs without passive health. |
| `proxy-halb-fixed-weights.json`, `proxy-halb-ignore-class.json`, `proxy-halb-score-all.json` | HALB ablations. |
| `proxy-halb-error-off.json`, `proxy-halb-error-off-passive-off.json` | HALB without error awareness, with and without passive health. |

The PB-24 amendment freeze raised `capacity_units` from 7 to 29, and from 16 to 80
in `proxy-halb-ignore-class.json`. It raised `lrt_ewma_alpha` from 0.1 to 0.2
where needed, so all eleven files use 0.2. The capacity rule for the second attempt
was written after the first attempt yielded no accepted value (EV-217). The first
attempt gave 25.19, 23.82 and 38.50 units; the second gave 29 (EV-219).

With the shared alpha, `proxy.json` and `proxy-lrt-decay.json` are byte-identical,
as are `proxy-passive-off.json` and `proxy-lrt-decay-passive-off.json`. The policy
flag still selects `lrt` or `lrt-decay`.

Both amendment replays and the before-and-after `config_hash` for every file are in
[`2026-12-08-pb24-amendment-values.json`](../docs/research/2026-12-08-pb24-amendment-values.json).
The older hashes belong to runs made before this freeze. The original measured
values and their run IDs are in
[`2026-12-08-pb24-values.json`](../docs/research/2026-12-08-pb24-values.json).
Evaluation runs use 200 VUs, and E04 offers 2,400 requests/s (EV-213, EV-217).

## PB-30 single-command evaluation report

`rust/target/release/pb30 [--results DIR]` (default `results/raw`) is read-only:
it takes no lab lock and writes no files. It fixes the evaluation result sets
and expected blocks in code (`pb25eval1` blocks 1–5 and `pb25eval2` blocks 4–5
with headline `pb25eval1:1,2,3` and `pb25eval2:4,5`; `pb26eval1`, `pb27eval1`,
`pb28eval1`, and `pb29eval2` blocks 1–5, excluding aborted `pb29eval1`), exits
non-zero if any expected block has no run folders, runs the five existing
`pb25`–`pb29` report functions in order, and prints `PAIRED VS LEAST REQUESTS`
(`E01`–`E07`) and `PAIRED PB-29 ABLATIONS VS FULL` (`E04` 2400 and `E05` 2940
of `pb29eval2`: `fixed-weights`, `ignore-class`, `score-all` vs `full`,
excluding AC-50), showing `P95 diff %` and `success diff pp` per block, median,
range, and `n` over valid pairs, plus excluded runs with their recorded reasons.

Verify determinism across two runs:

```sh
rust/target/release/pb30 --results results/raw > /tmp/pb30-1.txt
rust/target/release/pb30 --results results/raw > /tmp/pb30-2.txt
cmp /tmp/pb30-1.txt /tmp/pb30-2.txt
```

