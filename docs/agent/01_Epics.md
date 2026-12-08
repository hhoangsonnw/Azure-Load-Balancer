# 01 Epics

Each epic groups backlog items (PB) and maps to a blueprint phase step. An epic is done when
all its PB items are `done` and its exit criterion holds. Source: blueprint §03, §08.

| ID | Epic | Phase step | Scope (in) | Exit criterion | Blueprint |
|---|---|---|---|---|---|
| EP-01 | Foundations and worker | P1.1 | Toolchain, repo skeleton, Go/ReverseProxy learning, worker workload API, /healthz /readyz /metrics, Docker + Compose with 3 workers | `docker compose -f deploy/compose.yaml up -d --build` runs 3 healthy workers; repo checks pass | §03, ADR-01, ADR-08 |
| EP-02 | Proxy core | P1.1 | Registry, policy interface, health checker, request path, Round Robin, active-work accounting, 503, integration test | Requests flow through the proxy and a stopped worker is excluded within 5 s | §03, §05 |
| EP-03 | Baseline policies and k6 | P1.2 | k6 learning, smooth WRR, Least Requests, Least Response Time, P2C, CPU pinning, run record and config_hash | Repeatable pilot run with all five baselines and valid run records | §04, §06, §07 |
| EP-04 | HALB and observability | P1.3 | Prometheus/Grafana, CPU sampling and metric age, HALB scoring, idle decay, fallback, degraded mode, slow start, fixed-seed benchmark, upstream forwarding deadline, preliminary load characterization, passive health and its pilot, enhanced latency baseline (these four additions approved, EV-77) | Six-policy fixed-seed benchmark runs; fallback rate visible in Grafana | §04, ADR-07 |
| EP-05 | Local evaluation | P1.4 | Integrated passive-health check (approved, EV-77), pilot calibration and freezing, E01–E07, RQ2 ablations, analysis notebook | H1 evaluated on frozen settings and reported, whatever the result | §06, §07 |
| EP-06 | Release v0.1 | P1.5 | `make lab` quick start, README, diagrams, dataset, write-up, tag | v0.1.0 tagged; quick start works on a clean clone | §08, §09 |
| EP-07 | Azure infrastructure | P2.1 (outline) | Terraform core and lb roots, VMSS per ADR-05, bootstrap, ARM discovery, budget alerts, teardown | Workers come up without manual action; plan respects NFR-16, NFR-17, NFR-19, NFR-20, NFR-22 | §02, §03, ADR-04..09 |
| EP-08 | Azure validation and v0.2 | P2.2–P2.3 (outline) | E08 repair drills, Azure E01/E06/E07 configs A vs B, analysis, release, teardown verification | v0.2.0 tagged; teardown evidence recorded | §05, §06, §08 |
| EP-09 | Phase 3 extensions | P3 | E09 autoscale, E10 App Gateway and Front Door, in-region proxy VM, proxy HA | Not planned yet: no PB items until Gate 2 (NFR-21) passes | §05, §06, §08 |
| EP-10 | Interactive lab | P1 (extra, owner 2026-12-07) | Lab ownership lock, local helper and page that show and change the `make lab` stack | A cloned repo runs `make lab` and `make ui`; no overlap with measured runs; no request from another origin accepted | Design: `docs/superpowers/specs/2026-12-07-interactive-lab-ui-design.md` |
