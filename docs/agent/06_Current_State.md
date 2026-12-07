# 06 Current State

Update at the end of every session. This is the first place an agent looks to know where the work stands.

**Last updated:** 2026-12-07 (PB-52 stage 4 ran, `NOT PASSED`, blocked on OQ-118, EV-181; PB-51 done, `lrt-decay` included, EV-175 and EV-176; PB-50 done and cleaned up, EV-166, EV-172; PB-54 done and merged, EV-149 to EV-153; PB-49 done and merged, EV-146 to EV-148; normal-tier writer is `gpt-6-luna`, EV-135)
**Phase:** P0 done (EV-01, EV-02). Phase 1 in progress; the P1.1 exit criterion is met (EV-41). Gate 1 in force: no Azure spend (NFR-21).
**Next ready item:** none until the owner answers OQ-118. PB-52 is `blocked` on branch `pb-52-integrated-validation` (EV-181): code, tests and the 45-run stage are done; `lrt` and `lrt-decay` read `not shown`. PB-24 depends on PB-52. PB-51 was merged and pushed (EV-177). Push or merge only on the owner's word.

## What exists (index; detail and limitations in `11_System_Notes.md`, grep by PB ID or package)
- Proxy `cmd/proxy` + `internal/router`: policies `rr`, `wrr`, `lr`, `lrt`, `p2c`, `halb` (`-policy`), active-work accounting, 15 s forwarding deadline, passive health core (PB-48, off in both lab configs), `/metrics`.
- `internal/health` (readiness checker, worker CPU sampling), `internal/metrics`, `internal/runrecord` + `cmd/runrecord`, `internal/jsonkeys`.
- Worker `cmd/worker`: /light, /cpu, /io, health, metrics, readiness and workload fault signals.
- Local lab `deploy/compose.yaml`; `make lab` adds Prometheus and Grafana; k6 scripts in `experiments/k6/`.
- Experiments: `experiments/pilot.sh`, `benchmark.sh`, `climb.sh`, `analysis/` (incl. `pb50.py`, `pb51.py`); procedure in `experiments/README.md`.
- ADR-11 (passive health) and the PB-50 pilot plan in `docs/research/`.
- Policy `lrt-decay` (PB-51): `lrt` with idle decay, config block `lrt_decay.idle_ms`; included in formal runs beside `lrt` (EV-175). Limits in `11_System_Notes.md`.

## Warnings
- Do not use `lrt` results as a final baseline until F-A to F-C are resolved (EV-56, PB-48 to PB-52); `lrt-decay` addresses F-C only, and with passive health off it takes every pick of a backend that only fails (EV-175).
- Lab HALB values are provisional until PB-24 calibrates them (EV-142). Pilot load rate: 2050 requests/s (EV-151).
- Existing runs are learning, verification or pilot data, never evaluation results.
- A run name is used once; uncommitted changes under code, config, deploy or experiments make a run invalid.
- The P0 test VM was deleted; whether any resource remains in Azure is unchecked (OQ-04).

## What does not exist yet (do not assume it does)
- Calibrated HALB values (the lab ones are provisional); the "new worker" path of slow start (needs worker discovery); passive-health pilot values; detection and exclusion times (`detection_s` and the related measures of ADR-11 section 8); any evaluation results (existing runs are learning, verification or pilot data).

## Open questions
Agents: do not guess the answer. Use the default only if one is stated; otherwise ask.
Answered questions are in `10_Answered_Questions.md`: grep it before asking or choosing a value.

| ID | Question | Needed by | Default if unanswered | Status |
|---|---|---|---|---|
| OQ-04 | Is the P0 test resource group `rg-p0-test` deleted? | Before PB-33 | Check with `az group list` | open |
| OQ-05 | Remaining Azure credit and its expiry date | Before PB-33 | Assume $100 until checked | open |
| OQ-06 | VMSS mode (Flexible or Uniform without overprovisioning): automatic-repair support and per-instance public IPs | PB-35 | None; verify in Microsoft docs and record | open |
| OQ-07 | B2ats_v2 CPU-credit baseline and the Azure Monitor metric name for credits | PB-41 | None; verify | open |
| OQ-08 | Free monthly hours for B2ats_v2 under Azure for Students | PB-39 | Assume none | open |
| OQ-09 | East Asia prices for Standard LB and Standard public IPs | PB-39 | None; read the Retail Prices API | open |
| OQ-10 | Round-trip time from the owner's laptop to East Asia workers | PB-41 | Measure in pilot | open |
| OQ-11 | Can the owner create a Reader-only service principal on this subscription? | PB-37 | None; owner tries | open |
| OQ-12 | Does the Azure for Students credit renew after 12 months? | Phase 3 | Assume no | open |
| OQ-13 | Application Gateway v2 subnet NSG rule (GatewayManager 65200–65535) | Phase 3 | None; verify | open |
| OQ-22 | An early upstream reply (e.g. 413) stays buffered while a known-length upload is incomplete, until the upload ends or the server read timeout (10 s) passes (Go `ReverseProxy` body close; PB-09 path, no AC covers it). Fix, or accept? | PB-24 | None; ask (EV-39) | open |
| OQ-57 | An included latency variant is evaluated at factor 0.2, while the blueprint sweeps plain `lrt`'s factor on later pilots: in formal runs, do both keep 0.2, or may they differ (reported as a confound)? | PB-24 | None; ask (EV-67) | open |
| OQ-68 | A `docker stats` call that hangs until the measured phase ends leaves part of it unsampled and the run still valid (review of PB-17). Add a limit (call time, gap or sample count), and what value? | PB-24 | Keep EV-83: no minimum, the sample count is recorded | open |
| OQ-73 | At 50% of the weak worker's sustainable rate, method A did not throttle and all-class latency matched the unweakened setup (EV-93). What offered load does E05 use relative to the weak worker's capacity, and is latency also recorded per request class? | PB-24 | None; ask (EV-93) | open |
| OQ-85 | Do measured runs keep Prometheus and Grafana running? Today a pilot run does not stop them, and the run record does not say whether they ran | PB-24 | None; ask (EV-112) | open |
| OQ-99 | A worker that is down when the proxy starts and first becomes ready later is treated as the startup join and joins at full weight; only a later recovery ramps. Should it ramp? | PB-28 | Keep: startup join at full weight (EV-133) | open |
| OQ-100 | `halb.slow_start_ms` has no upper bound (9223372036854775807 loads and the ramp never ends). Pick a bound, or accept (like OQ-14 for worker values)? | PB-24 | Accept, no bound (EV-133) | open |
| OQ-106 | At 1050 requests/s with 50 VUs every benchmark run dropped requests and two of the first six exceeded 1% (EV-143). Do evaluation runs keep 50 VUs, and what host conditions are required before a run? | PB-24 | None; ask | open |
| OQ-108 | One burst of dropped requests ends a capacity climb (`pb54-two-4200`, EV-150). Should PB-24's capacity climbs confirm a failing step before ending, and by what written rule? | PB-24 | None; ask | open |
| OQ-110 | A run that overlaps a Mac sleep can be recorded valid (EV-161). Should the run record detect host sleep and invalidate the run, and by what written rule? | PB-24 | None; ask. Until then keep the lid open and check `pmset -g log` | open |
| OQ-118 | Stage 4 is `NOT PASSED` only because `lrt` PF2 and `lrt-decay` PF3a and PF3b2 were not exposed (no rejection test fired). Does `f5-c2000` with passive health on enter the freeze for all seven policies with these marked not shown, is something rerun, or something else? | PB-52, PB-24 | None; ask (EV-181) | open |
