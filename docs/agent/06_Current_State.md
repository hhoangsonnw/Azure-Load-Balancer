# 06 Current State

Update at the end of every session. This is the first place an agent looks to know where the work stands.

**Last updated:** 2026-12-08 (PB-57 interactive lab done, EV-209 to EV-211; PB-24 accepted by the owner with preliminary decisions, EV-207)
**Phase:** P0 done (EV-01, EV-02). Phase 1 in progress; the P1.1 exit criterion is met (EV-41). Gate 1 in force: no Azure spend (NFR-21).
**Next ready item:** none is started. PB-57 is done (EV-211). Next: the agent's proposal for the open calibration and evaluation-design points (EV-207) for the owner to decide. PB-25 is **not started** and needs the owner's approval; so does any new measurement campaign. Push or merge only on the owner's word.

## What exists (index; detail and limitations in `11_System_Notes.md`, grep by PB ID or package)
- Proxy `cmd/proxy` + `internal/router`: policies `rr`, `wrr`, `lr`, `lrt`, `p2c`, `halb` (`-policy`), active-work accounting, 15 s forwarding deadline, passive health core (PB-48, off in both lab configs), `/metrics`.
- `internal/health` (readiness checker, worker CPU sampling), `internal/metrics`, `internal/runrecord` + `cmd/runrecord`, `internal/jsonkeys`.
- Worker `cmd/worker`: /light, /cpu, /io, health, metrics, readiness and workload fault signals.
- Local lab `deploy/compose.yaml`; `make lab` adds Prometheus and Grafana; k6 scripts in `experiments/k6/`.
- Experiments: `experiments/pilot.sh`, `benchmark.sh`, `climb.sh`, `analysis/` (incl. `pb50.py`, `pb51.py`); procedure in `experiments/README.md`.
- ADR-11 (passive health) and the PB-50 pilot plan in `docs/research/`.
- Policy `lrt-decay` (PB-51): `lrt` with idle decay, config block `lrt_decay.idle_ms`; included in formal runs beside `lrt` (EV-175). Limits in `11_System_Notes.md`.
- Calibration and freeze (PB-24, PB-56): values and run IDs in `docs/research/2026-12-08-pb24-values.json`; eleven frozen files in `config/frozen/`; three HALB ablation switches.
- Interactive lab (PB-57): `make ui`, a local page for watching and changing the `make lab` stack; one lab lock for every entry point. Demonstration only.

## Warnings
- Do not use `lrt` results as a final baseline until F-A to F-C are resolved (EV-56, PB-48 to PB-52); `lrt-decay` addresses F-C only, and with passive health off it takes every pick of a backend that only fails (EV-175).
- Lab HALB values (`config/proxy.compose.json`) are provisional; evaluation runs use `config/frozen/` (EV-198, EV-201), set with `PROXY_CONFIG`. Pilot load rate: 2050 requests/s (EV-151). Frozen concurrent capacity 7 is not accepted as a saturation reference, and plain `lrt` alpha 0.1 is due to become 0.2 (EV-207).
- Existing runs are learning, verification or pilot data, never evaluation results.
- A run name is used once; uncommitted changes under code, config, deploy or experiments make a run invalid.
- The P0 test VM was deleted; whether any resource remains in Azure is unchecked (OQ-04).

## What does not exist yet (do not assume it does)
- the "new worker" path of slow start (needs worker discovery); passive-health pilot values; detection and exclusion times (`detection_s` and the related measures of ADR-11 section 8); any evaluation results (existing runs are learning, verification or pilot data).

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
| OQ-125 | The `light` (12,400) and E04 (4,000) pool capacities are limits of the test setup (load generator, virtual users), not of the workers. Do the E01 to E04 loads still derive from them, and do they satisfy AC-27's "RR sustainable capacity" (judged met on the approved plan rule, EV-187, EV-188)? **Owner (EV-207): resolve before PB-25; separate worker capacity from testbed and generator limits; proposal due after PB-57.** | PB-25 | None; ask (EV-197) | open |
| OQ-126 | Plain `lrt` gave no valid run at 2,000 requests/s on the E04 mix (one run at 50 VUs, one at 200); 2,000 is 50% of the E04 pool capacity and evaluation runs use 50 VUs (OQ-106). What E04 load and VU number do evaluation runs use? **Owner (EV-207): resolve before PB-25; do not lower load to hide `lrt` behaviour; propose a reporting rule fixed in advance; investigate concentration from existing logs first.** | PB-25 | None; ask (EV-196) | open |
| OQ-127 | Accept for evaluation: concurrent capacity 7 from a knee on the noisy `light` P95 (one in-flight `cpu` request, 14 units, exceeds it); cost units measured at low load; `lrt` 0.1 chosen on a difference inside noise, in a sweep run at 25% of the pool rate instead of the approved 50%, with 200 VUs instead of 50? **Owner (EV-207): cost units and the sweep accepted with limits; capacity 7 not accepted (amendment with fresh runs to be proposed); common alpha 0.2 preferred, frozen files not yet changed.** | PB-25 | Keep the frozen values (EV-197, EV-198) | open |
| OQ-128 | Accept the configurations added after review: smooth weighted RR weights 8/17/17 (from the one-worker rates) for runs with the weak worker, and the two error-awareness-off files? Runs with the weak worker therefore use a different primary `config_hash` (`proxy-weak-a.json`) from runs with equal workers (`proxy.json`); the two differ only in `weight`, which only smooth weighted RR reads. This is a second exception to the one frozen `config_hash` of NFR-04 and AC-27, after the `lrt-decay` file (EV-187). **Owner (EV-207): accepted, subject to a check of contents, hashes and isolation.** | PB-25 | Keep them (EV-200) | open |
