# 06 Current State

Update at the end of every session. This is the first place an agent looks to know where the work stands.

**Last updated:** 2026-12-21 (PB-32 `doing` on `pb-32-release-v0.1.0`: write-up, dataset and manifest ready, EV-262; tag and push wait for the owner; PB-59 registered, EV-261)
**Phase:** P0 done (EV-01, EV-02). Phase 1 in progress; the P1.1 exit criterion is met (EV-41). Gate 1 in force: no Azure spend (NFR-21).
**Next ready item:** PB-32 is `doing` (EV-262): AC-33 needs the `v0.1.0` tag, the release asset and the answer to OQ-136. Push, merge and tag only on the owner's word. Then PB-59 (HALB redesign design round, AC-64, EV-261), which continues on branch `pb-59-halb-redesign`.

## What exists (index; detail and limitations in `11_System_Notes.md`, grep by PB ID or package)
- Proxy `cmd/proxy` + `internal/router`: policies `rr`, `wrr`, `lr`, `lrt`, `p2c`, `halb` (`-policy`), active-work accounting, 15 s forwarding deadline, passive health core (PB-48, off in both lab configs), `/metrics`.
- `internal/health` (readiness checker, worker CPU sampling), `internal/metrics`, `internal/runrecord` + `cmd/runrecord`, `internal/jsonkeys`.
- Worker `cmd/worker`: /light, /cpu, /io, health, metrics, readiness and workload fault signals.
- Local lab `deploy/compose.yaml`; `make lab` adds Prometheus and Grafana; k6 scripts in `experiments/k6/`.
- Experiments: `experiments/pilot.sh`, `benchmark.sh`, `climb.sh`; Rust drivers and analysis in `rust/` (`make build-rust` builds `check-trace`, `pb24`–`pb30`, `pb50`–`pb52`, `pb24-cost-runs`, `pb24-lrt-runs`, `cloudadapt-util`); procedure in `experiments/README.md`. PB-25: `rust/target/release/pb25 run` (98-run E01/E02 campaign) and `report` (read-only AC-28 check and counts), EV-239.
- ADR-11 (passive health) and the PB-50 pilot plan in `docs/research/`.
- Policy `lrt-decay` (PB-51): `lrt` with idle decay, config block `lrt_decay.idle_ms`; included in formal runs beside `lrt` (EV-175). Limits in `11_System_Notes.md`.
- E05 (PB-27): `rust/target/release/pb27` (`run`, `report`) plans 35 runs at 2,940 requests/s with the half-CPU worker; matched passive-off runs behind `--passive-off`. Primary campaign `pb27eval1` finished (`13/35` valid, `0` ejections so no `--passive-off` required, H1 not supported, EV-247).
- E06 and E07 (PB-28): `rust/target/release/pb28` (`run`, `report`) plans 70 runs (35 E06 slowdown + 35 E07 `worker1:kill:20`) at 2,050 req/s `/light` with `ASSIGNMENT_LOG=true`; `cmd/runrecord` captures Docker `kill`-event origin and computes ADR-11 §8 `detection_summary` (`detection_s`, `passive_ejection_s`, `effective_exclusion_s`) and `runs.csv` `detection_s` (EV-248, EV-249). Campaign `pb28eval1` finished (`69/70` valid: `35/35` E06, `34/35` E07, `AC-30` PASS on all 34 valid E07 runs, EV-250).
- RQ2 ablations (PB-29): `rust/target/release/pb29` (`run`, `report`) plans 60 HALB runs across 5 blocks: 40 component ablations (`full`, `fixed-weights`, `ignore-class`, `score-all` on E04 `2,400` + E05 `2,940` `WEAK=a`) and 20 `AC-50` 2x2 runs (`error_awareness x passive_health` on `/light` `2,050` with `FAULTS=worker1:15:45` and `config/worker.fault-sample.json`) (EV-251, EV-252). Campaign `pb29eval2` finished (`45/60` valid: `15/20` E04, `10/20` E05, `20/20` AC-50; aborted `pb29eval1` 25 runs excluded and never pooled, EV-255).
- Analysis tool (PB-30): `rust/target/release/pb30` reprints every report figure and adds the paired differences in one command (EV-258).
- Diagrams (PB-31): `docs/diagrams/c4-context`, `c4-container` and `failure-sequence` (`.html` source, `.png` render), shown in the README (EV-260).
- Calibration and freeze (PB-24, PB-56): values and run IDs in `docs/research/2026-12-08-pb24-values.json`, amended values and current hashes in `2026-12-08-pb24-amendment-values.json`; eleven frozen files in `config/frozen/`; three HALB ablation switches.
- Interactive lab (PB-57): `make ui`, a local page for watching and changing the `make lab` stack; one lab lock for every entry point. Demonstration only.
- Routing demo (PB-58): the page has an Algorithm Explorer tab that steps the real policies on synthetic inputs, and live dots drawn from new assignments. Do not use it during a measured run.

## Warnings
- Do not use `lrt` results as a final baseline until F-A to F-C are resolved (EV-56, PB-48 to PB-52); `lrt-decay` addresses F-C only, and with passive health off it takes every pick of a backend that only fails (EV-175).
- Lab HALB values (`config/proxy.compose.json`) are provisional; evaluation runs use `config/frozen/` (EV-198, EV-201, EV-220), set with `PROXY_CONFIG`. Pilot load rate: 2050 requests/s (EV-151). Capacity 29 comes from a second attempt written after the first gave no value; report both (EV-217, EV-219; limits in `11_System_Notes.md`). `lrt` and `lrt-decay` share a `config_hash`: group runs by policy too.
- Existing runs before PB-25 are learning, verification or pilot data, never evaluation results. The E01 and E02 evaluation runs are `pb25eval1` and `pb25eval2` (EV-239); the E03 and E04 runs are `pb26eval1` (EV-242); the E05 runs are `pb27eval1` (EV-247); the E06 and E07 runs are `pb28eval1` (EV-250); the RQ2 ablations and AC-50 2x2 runs are `pb29eval2` (with aborted `pb29eval1` excluded and never pooled, EV-255); `results/raw/pb25eval*`, `results/raw/pb26eval*`, `results/raw/pb27eval*`, `results/raw/pb28eval*`, and `results/raw/pb29eval*` are not committed.
- A run name is used once; uncommitted changes under code, config, deploy, experiments or `rust` (excluding `rust/target`) make a run invalid.
- The P0 test resource group is gone (OQ-04 answered, EV-262). Five other resource groups exist in the subscription; whether any is this project's is open (OQ-136).

## What does not exist yet (do not assume it does)
- the "new worker" path of slow start (needs worker discovery); passive-health pilot values.

## Open questions
Agents: do not guess the answer. Use the default only if one is stated; otherwise ask.
Answered questions are in `10_Answered_Questions.md`: grep it before asking or choosing a value.

| ID | Question | Needed by | Default if unanswered | Status |
|---|---|---|---|---|
| OQ-05 | Remaining Azure credit and its expiry date | Before PB-33 | Assume $100 until checked | open |
| OQ-06 | VMSS mode (Flexible or Uniform without overprovisioning): automatic-repair support and per-instance public IPs | PB-35 | None; verify in Microsoft docs and record | open |
| OQ-07 | B2ats_v2 CPU-credit baseline and the Azure Monitor metric name for credits | PB-41 | None; verify | open |
| OQ-08 | Free monthly hours for B2ats_v2 under Azure for Students | PB-39 | Assume none | open |
| OQ-09 | East Asia prices for Standard LB and Standard public IPs | PB-39 | None; read the Retail Prices API | open |
| OQ-10 | Round-trip time from the owner's laptop to East Asia workers | PB-41 | Measure in pilot | open |
| OQ-11 | Can the owner create a Reader-only service principal on this subscription? | PB-37 | None; owner tries | open |
| OQ-12 | Does the Azure for Students credit renew after 12 months? | Phase 3 | Assume no | open |
| OQ-13 | Application Gateway v2 subnet NSG rule (GatewayManager 65200–65535) | Phase 3 | None; verify | open |
| OQ-132 | AC-29 and EV-77 ask for matched passive-off runs if ejection affects E05 ("any ejection in a primary run"). EV-243 makes only an `ejected` event in a HALB or Least Requests run trigger them, and runs them for those two. Should an ejection in another policy's run also trigger them? | PB-27 campaign | HALB and Least Requests only (EV-243); the report prints both counts | open |
| OQ-134 | Why does `worker1` get little or no traffic in some AC-50 runs? Unproven hypothesis from code reading: latency is observed only on complete replies below 500, an unpicked worker's estimate drifts toward the reference, and two distinct draws never pick the strictly worst of three, so avoidance may reinforce itself; per-worker assignments were not recorded (`ASSIGNMENT_LOG=false`). | Before any AC-50 effect claim | Report per run and claim no effect size | open |
| OQ-136 | AC-33 needs "no project groups" in `az group list`. On 2026-12-21 the subscription holds five resource groups not named for this project (names given to the owner in the session; not recorded in this public repository). Does any of them belong to CloudAdapt? | PB-32 (AC-33) | None: the owner says | open |
