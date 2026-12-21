# 04 Product Backlog

Ordered. Take the first `todo` item whose `depends on` items are all `done`, unless the owner
names another. Estimates are hours (one or two evenings). Status: `todo` · `doing` · `done` ·
`blocked` · `outline` (Phase 2: refine into `todo` items before starting) · `retired`.
Record actual hours when an item is done.

> Estimate note: P1.1 items add up to 34 h against the blueprint's 24 h, because tool learning
> (PB-01, PB-03: 5 h) is now explicit; no breakdown is recorded for the other 5 h. Phase 1 totals 102 h with PB-47 (blueprint: 90 h); the Phase 2
> outline totals 51 h (blueprint: 60 h, the rest is buffer). PB-55 (EV-126) adds a 2 h reference estimate.
> PB-48 to PB-54 (failure handling, EV-59, EV-64) add 24 h of reference estimates: 126 h in Phase 1.
> Owner (PB-12, EV-42): estimates are reference only. The work is self-paced and progress is judged
> by finished items and their acceptance checks. PB-12 changed no estimate. "Actual" is agent
> session wall-clock from PB-05 on (no basis is recorded for PB-01 to PB-04). The owner's own
> hours will not be recorded.

## Phase 1: local (Gate 1: no Azure spend)
| ID | Epic | Item | Est | Status | AC | Depends on | Actual |
|---|---|---|---|---|---|---|---|
| PB-01 | EP-01 | Toolchain check: install or confirm Go (latest stable, OR-08), Docker Desktop (fix and record CPU/memory), Compose, git, k6; record versions | 2 | done | AC-01 | — | 0.5 |
| PB-02 | EP-01 | Repo init: `go mod init` (module path from OQ-01), blueprint skeleton dirs, `.gitignore`, MIT LICENSE, Makefile (`check`, `test`, `lab` stub), README stub, copy this pack in | 2 | done | AC-02 | PB-01 | 0.5 |
| PB-03 | EP-01 | Learning: toy reverse proxy with `httputil.ReverseProxy`; answer from the Go source when ServeHTTP returns relative to copying the body | 3 | done | AC-03 | PB-02 | 1 |
| PB-04 | EP-01 | Worker workload API: /light, /cpu, /io, request IDs, JSON config + flags | 3 | done | AC-04 | PB-02 | 0.5 |
| PB-05 | EP-01 | Worker /healthz, /readyz, /metrics (client_golang), signal-only fault flag | 3 | done | AC-05 | PB-04 | 0.4 |
| PB-06 | EP-01 | Worker Dockerfile (static, multi-arch) and Compose with 3 workers; propose ports in config and confirm with owner (OQ-02) | 3 | done | AC-06 | PB-05 | 0.3 |
| PB-07 | EP-02 | Proxy registry from JSON config (synchronized) and `Pick(requestClass, eligibleBackends)` interface; route-to-class mapping | 3 | done | AC-07 | PB-03 | 0.3 |
| PB-08 | EP-02 | Health checker probing /readyz (2 s / 1 s / 2 failures) with state machine and fake clock | 4 | done | AC-08 | PB-07 | 1.0 |
| PB-09 | EP-02 | Proxy request path: per-backend transport (idle connections per backend from config, OQ-17), Round Robin, 503 on empty pool, no retries, timeouts, size limit | 4 | done | AC-10 | PB-07, PB-08 | 0.8 |
| PB-10 | EP-02 | Active-work reserve/release around ServeHTTP on success, error and cancel paths | 3 | done | AC-11 | PB-03, PB-09 | 0.6 |
| PB-11 | EP-02 | Integration test on the Compose lab: stopped worker excluded within 5 s (P1.1 exit) | 3 | done | AC-09 | PB-06, PB-08, PB-10 | 0.6 |
| PB-12 | EP-02 | Re-estimate: actual vs estimate for PB-01..11; review remaining Phase 1 estimates | 1 | done | AC-12 | PB-11 | 0.1 |
| PB-13 | EP-03 | Learning: k6 constant-arrival-rate script against the lab; export summary JSON; read dropped iterations | 3 | done | AC-13 | PB-11 | 0.2 |
| PB-14 | EP-03 | Smooth weighted RR and Least Requests (rotating ties) | 3 | done | AC-14 | PB-11 | 0.9 |
| PB-15 | EP-03 | Least Response Time (EWMA) and P2C (seeded RNG) | 3 | done | AC-15 | PB-14 | 0.8 |
| PB-16 | EP-03 | CPU pinning in Compose and a pilot-run procedure (warm-up, run size) | 3 | done | AC-16 | PB-13 | 0.8 |
| PB-17 | EP-03 | Run record: CSV writer with all §07 fields, config_hash, git_commit, validity rules | 3 | done | AC-17, AC-18 | PB-13 | 3.0 |
| PB-47 | EP-03 | Weak-worker method pilot for E05: compare `--cpus 0.5`, 10 ms CFS period, doubled `cpu_rounds` (ADR-10) | 2 | done | AC-42 | PB-16, PB-17 | 3.7 |
| PB-53 | EP-04 | Upstream forwarding deadline for every request (ADR-11 §13; design approved, EV-77) | 3 | done | AC-51 | PB-15 | 2.2 |
| PB-48 | EP-04 | Passive health core: state machine, shared outcome classification and attribution, derived eligibility, probation, fail-open, config block, deterministic and concurrency tests (ADR-11; design approved, EV-77) | 4 | done | AC-43, AC-44, AC-45, AC-53 | PB-15, PB-53 | 2.3 |
| PB-49 | EP-04 | Worker workload fault (error and slowdown profiles, signal controls per OQ-51) and per-run passive-health event file | 4 | done | AC-46 | PB-17, PB-48 | 3.4 |
| PB-54 | EP-04 | Preliminary load characterization for the passive-health pilot | 2 | done | AC-52 | PB-16, PB-17, PB-53 | 5.7 |
| PB-50 | EP-04 | Passive-health pilot: screening and selection on rr, lr, lrt (stages 2 and 3) | 4 | done | AC-47 | PB-16, PB-17, PB-49, PB-54 | 20.8 |
| PB-51 | EP-04 | Enhanced latency baseline: compare bounded remeasurement with idle decay, implement the chosen named variant, run its predefined inclusion check | 4 | done | AC-48 | PB-48, PB-50 | 4.5 |
| PB-18 | EP-04 | Learning: Prometheus + Grafana in Compose scraping proxy and workers; first dashboard; proxy records each request's backend assignment and time (deferred from PB-11, EV-44) | 4 | done | AC-19 | PB-11 | 0.5 |
| PB-19 | EP-04 | Worker CPU sampling every 2 s and metric age available to the proxy (mechanism: OQ-03) | 3 | done | AC-20 | PB-18 | 0.7 |
| PB-20 | EP-04 | HALB scoring terms, class weight profiles, P2C sampling, error term fed by the shared outcome classification | 4 | done | AC-21, AC-54 | PB-15, PB-19, PB-48 | 1.6 |
| PB-55 | EP-03 | Reject repeated JSON keys in the proxy and worker config loaders and in `config_hash`, so one hash cannot stand for two effective configs (proposed in EV-122, approved EV-126) | 2 | done | AC-56 | PB-17, PB-20 | 1.1 |
| PB-21 | EP-04 | HALB idle decay and stale-metric fallback with counter | 3 | done | AC-22, AC-23 | PB-20 | 0.9 |
| PB-22 | EP-04 | HALB degraded mode and slow start for rejoining workers, after readiness recovery and after a passive-health probe | 3 | done | AC-24, AC-25 | PB-21 | 3.5 |
| PB-23 | EP-04 | Fixed-seed benchmark for all six policies; Grafana panels for routing decisions and fallback; the 5% fallback flag in the run record (AC-23, OQ-95, EV-128) | 3 | done | AC-26 | PB-17, PB-22 | 1.4 |
| PB-52 | EP-05 | Integrated-system validation and passive-health generality check on all policies (stage 4) | 3 | done | AC-49, AC-55 | PB-23, PB-50, PB-51 | 4.1 |
| PB-56 | EP-04 | HALB ablation switches: fixed weights, no request classes, minimum over all workers (exact definitions asked at planning; OQ-119) | 2 | done | AC-27 | PB-22 | 0.8 |
| PB-24 | EP-05 | Pilot calibration (capacity, cost units, reference latencies) and freeze config_hash | 4 | done | AC-27 | PB-16, PB-23, PB-47, PB-51, PB-52, PB-56 | 5.2 |
| PB-57 | EP-10 | Interactive lab: one lab lock for every entry point, a local helper and a page that show and change the `make lab` stack (owner, EV-203) | 4 | done | AC-57, AC-58, AC-59, AC-60 | PB-24 | 4.5 |
| PB-58 | EP-10 | Routing demo: live dots from new assignments with a shared budget, and an Algorithm Explorer tab that steps the real Go policies on synthetic inputs (owner, EV-222) | 4 | done | AC-61, AC-62, AC-63 | PB-57 | 1.6 |
| PB-25 | EP-05 | E01 steady and E02 ramp, all policies | 3 | done | AC-28 | PB-24 | 9.4 |
| PB-26 | EP-05 | E03 spike and E04 mixed work | 3 | done | AC-28 | PB-24 | 6.0 |
| PB-27 | EP-05 | E05 unequal capacity: H1 evaluation (≥ 5 paired runs) | 4 | done | AC-29 | PB-24 | 2.5 |
| PB-28 | EP-05 | E06 slowdown and E07 failure, incl. local failure drill | 4 | done | AC-28, AC-30 | PB-24 | 5.0 |
| PB-29 | EP-05 | RQ2 ablations (fixed weights, no classes, min over all workers; error term × passive ejection) | 3 | done | AC-28, AC-50 | PB-27 | 6.0 |
| PB-30 | EP-05 | Rust analysis tool (`rust/`): paired differences, median, range, n (`OR-13`) | 4 | done | AC-31 | PB-25, PB-26, PB-27, PB-28, PB-29 | 1.3 |
| PB-31 | EP-06 | `make lab` quick start, README, C4 and failure-sequence diagrams | 3 | done | AC-32 | PB-30 | 0.6 |
| PB-32 | EP-06 | Publish dataset and write-up; tag v0.1.0 | 3 | done | AC-33 | PB-31 | 3 |
| PB-59 | EP-04 | HALB redesign, design round: root cause, candidates, exploratory lab and simulator, choose and freeze one candidate with its validation rules (owner, EV-261); historical HALB and v0.1.0 untouched | 4 | todo | AC-64 | PB-32 | |

## Phase 2: Azure (outline; refine after v0.1, Gate 1)
| ID | Epic | Item | Est | Status | AC | Depends on | Actual |
|---|---|---|---|---|---|---|---|
| PB-33 | EP-07 | Learning: Terraform basics with `validate`/`plan` only | 4 | outline | AC-34 | PB-32 | |
| PB-34 | EP-07 | Core root: resource group, VNet, subnet, NSGs, worker public IPs | 4 | outline | AC-34 | PB-33 | |
| PB-35 | EP-07 | VMSS per ADR-05 with Application Health Extension and automatic repair (confirm mode support, OQ-06) | 4 | outline | AC-34 | PB-34 | |
| PB-36 | EP-07 | amd64 build, Storage bootstrap, cloud-init and systemd | 4 | outline | AC-35 | PB-35 | |
| PB-37 | EP-07 | ARM discovery with Reader-only principal; last-good snapshot | 4 | outline | AC-36 | PB-35 | |
| PB-38 | EP-07 | lb root: Standard LB with probe | 3 | outline | AC-34 | PB-35 | |
| PB-39 | EP-07 | Budget alerts, tags, teardown script and checklist | 3 | outline | AC-37, AC-38 | PB-34 | |
| PB-40 | EP-07 | First apply session (owner approves each apply) and smoke test | 4 | outline | AC-35, AC-38 | PB-36, PB-37, PB-38, PB-39 | |
| PB-41 | EP-07 | RTT pilot to East Asia; confirm CPU-credit metric name (OQ-07) | 3 | outline | AC-40 | PB-40 | |
| PB-42 | EP-08 | E08 repair drills (≥ 3) with 2 workers | 4 | outline | AC-39 | PB-41 | |
| PB-43 | EP-08 | Azure E01, E06, E07: configs A vs B | 4 | outline | AC-40 | PB-41 | |
| PB-44 | EP-08 | Azure analysis added to Rust analysis tool | 4 | outline | AC-31 | PB-42, PB-43 | |
| PB-45 | EP-08 | v0.2 write-up and release | 4 | outline | AC-41 | PB-44 | |
| PB-46 | EP-08 | Teardown verification and final cost review | 2 | outline | AC-38 | PB-45 | |

## P1.1: estimate vs actual (PB-12, EV-42)
Basis of "Actual": PB-05 to PB-11 agent session wall-clock; PB-01 to PB-04 not recorded.

| Item | Estimate (h) | Actual (h) |
|---|---|---|
| PB-01 (learning) | 2 | 0.5 |
| PB-02 (normal) | 2 | 0.5 |
| PB-03 (learning) | 3 | 1.0 |
| PB-04 (normal) | 3 | 0.5 |
| PB-05 (normal) | 3 | 0.4 |
| PB-06 (normal) | 3 | 0.3 |
| PB-07 (normal) | 3 | 0.3 |
| PB-08 (risky) | 4 | 1.0 |
| PB-09 (normal) | 4 | 0.8 |
| PB-10 (risky) | 3 | 0.6 |
| PB-11 (normal) | 3 | 0.6 |
| Total, 11 items | 33 | 6.5 |
