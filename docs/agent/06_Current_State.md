# 06 Current State

Update at the end of every session. This is the first place an agent looks to know where the work stands.

**Last updated:** 2026-12-16 (PB-26 build stage done on branch `pb-26-e03-e04`, EV-240, EV-241; the 70-run campaign has not run, the owner's go is needed)
**Phase:** P0 done (EV-01, EV-02). Phase 1 in progress; the P1.1 exit criterion is met (EV-41). Gate 1 in force: no Azure spend (NFR-21).
**Next ready item:** PB-26 stays `doing`: code, tests and review are done (EV-241); next is the E03 and E04 campaign, `python3 experiments/analysis/pb26.py run <prefix>` (70 runs, about 4 hours by PB-25's pace; result sets never pooled), then `report`, the EV entry and the Done steps. Needs the owner's go and Docker at 8 CPUs and 8,322,383,872 bytes (EV-232). PB-25 is merged into `main` (`93aba01`); nothing is pushed. Push or merge only on the owner's word.

## What exists (index; detail and limitations in `11_System_Notes.md`, grep by PB ID or package)
- Proxy `cmd/proxy` + `internal/router`: policies `rr`, `wrr`, `lr`, `lrt`, `p2c`, `halb` (`-policy`), active-work accounting, 15 s forwarding deadline, passive health core (PB-48, off in both lab configs), `/metrics`.
- `internal/health` (readiness checker, worker CPU sampling), `internal/metrics`, `internal/runrecord` + `cmd/runrecord`, `internal/jsonkeys`.
- Worker `cmd/worker`: /light, /cpu, /io, health, metrics, readiness and workload fault signals.
- Local lab `deploy/compose.yaml`; `make lab` adds Prometheus and Grafana; k6 scripts in `experiments/k6/`.
- Experiments: `experiments/pilot.sh`, `benchmark.sh`, `climb.sh`, `analysis/` (incl. `pb50.py`, `pb51.py`); procedure in `experiments/README.md`. PB-25: `analysis/pb25.py run` (98-run E01/E02 campaign) and `report` (read-only AC-28 check and counts), EV-239.
- ADR-11 (passive health) and the PB-50 pilot plan in `docs/research/`.
- Policy `lrt-decay` (PB-51): `lrt` with idle decay, config block `lrt_decay.idle_ms`; included in formal runs beside `lrt` (EV-175). Limits in `11_System_Notes.md`.
- Calibration and freeze (PB-24, PB-56): values and run IDs in `docs/research/2026-12-08-pb24-values.json`, amended values and current hashes in `2026-12-08-pb24-amendment-values.json`; eleven frozen files in `config/frozen/`; three HALB ablation switches.
- Interactive lab (PB-57): `make ui`, a local page for watching and changing the `make lab` stack; one lab lock for every entry point. Demonstration only.
- Routing demo (PB-58): the page has an Algorithm Explorer tab that steps the real policies on synthetic inputs, and live dots drawn from new assignments. Do not use it during a measured run.

## Warnings
- Do not use `lrt` results as a final baseline until F-A to F-C are resolved (EV-56, PB-48 to PB-52); `lrt-decay` addresses F-C only, and with passive health off it takes every pick of a backend that only fails (EV-175).
- Lab HALB values (`config/proxy.compose.json`) are provisional; evaluation runs use `config/frozen/` (EV-198, EV-201, EV-220), set with `PROXY_CONFIG`. Pilot load rate: 2050 requests/s (EV-151). Capacity 29 comes from a second attempt written after the first gave no value; report both (EV-217, EV-219; limits in `11_System_Notes.md`). `lrt` and `lrt-decay` share a `config_hash`: group runs by policy too.
- Existing runs before PB-25 are learning, verification or pilot data, never evaluation results. The E01 and E02 evaluation runs are `pb25eval1` and `pb25eval2` (EV-239); `results/raw/pb25eval*` is not committed.
- A run name is used once; uncommitted changes under code, config, deploy or experiments make a run invalid.
- The P0 test VM was deleted; whether any resource remains in Azure is unchecked (OQ-04).

## What does not exist yet (do not assume it does)
- the "new worker" path of slow start (needs worker discovery); passive-health pilot values; detection and exclusion times (`detection_s` and the related measures of ADR-11 section 8); evaluation results for E03 to E07 and ablations (E01 and E02 exist, EV-239).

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
