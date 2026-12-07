# 06 Current State

Update at the end of every session. This is the first place an agent looks to know where the work stands.

**Last updated:** 2026-12-07 (PB-52 done, `f5-c2000` enters the freeze with three cases `not shown`, EV-181 to EV-183; PB-51 done, `lrt-decay` included, EV-175 and EV-176; PB-50 done and cleaned up, EV-166, EV-172; PB-54 done and merged, EV-149 to EV-153; PB-49 done and merged, EV-146 to EV-148; normal-tier writer is `gpt-6-luna`, EV-135)
**Phase:** P0 done (EV-01, EV-02). Phase 1 in progress; the P1.1 exit criterion is met (EV-41). Gate 1 in force: no Azure spend (NFR-21).
**Next ready item:** PB-24 is `doing` on branch `pb-24-calibrate-freeze` (risky tier, EV-185). The calibration tooling passed review (EV-192) and a real smoke test (EV-193); next is the calibration campaign, run by the owner with the command in `experiments/README.md` (PB-24 section), prefix `pb24`; no commit while it runs. Plan: `docs/research/2026-12-07-pb24-calibration-plan.md`. PB-56 (HALB ablation switches) must be done before the PB-24 freeze. Push or merge only on the owner's word.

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
| OQ-99 | A worker that is down when the proxy starts and first becomes ready later is treated as the startup join and joins at full weight; only a later recovery ramps. Should it ramp? | PB-28 | Keep: startup join at full weight (EV-133) | open |
