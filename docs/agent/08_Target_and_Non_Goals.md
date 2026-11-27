# 08 Target State and Non-Goals

What "finished" looks like per phase, and what must never be built. Source: blueprint §01, §08, §09.

## Target state
| Milestone | Looks like | Epics |
|---|---|---|
| v0.1 (end of Phase 1, local) | `make lab` starts a Go proxy with six policies, three Docker workers, Prometheus and Grafana on the M1. E01–E07 and the ablations have run on frozen settings. H1 is reported honestly, including a null or negative result. Dataset, notebook and write-up are public. | EP-01..EP-06 |
| v0.2 (end of Phase 2, Azure) | Three B2ats_v2 workers in an East Asia VMSS, built and destroyed by Terraform. The laptop proxy (config A) is compared with a Standard LB (config B). At least three repair drills have recorded evidence. Teardown is verified and spend is within NFR-19. | EP-07, EP-08 |
| Phase 3 and later courses | Only after Gate 2 (NFR-21): E09 autoscaling, E10 App Gateway / Front Door runs, in-region proxy VM with 2 workers, proxy HA, multi-region. Graduation-project extension: HALB load signal for autoscaling. | EP-09 |

**The 60-second demo (target):** mixed-load spike → HALB vs Least Requests → backend fault →
traffic shifts within seconds → Azure repair evidence minutes later → cost per million successful requests.

## Non-goals (never build, at any phase)
- Machine learning in routing or classification (classification is a fixed route-to-class map).
- Kubernetes or AKS (ADR-02).
- A business application, real users, real or sensitive data.
- Production SLA or claims of production high availability for a single-proxy, single-region setup.
- Session state, sticky sessions or database failover (ADR-03).
- Automatic retries of requests.
- Public fault-injection or workload-control endpoints (NFR-18).
- Any Azure resource outside East Asia, any size other than B2ats_v2, or more than 6 vCPU (NFR-20).

## Not now (allowed later, not before its gate)
- Anything Azure before v0.1 (Gate 1).
- App Gateway, Front Door, autoscaling, proxy VM, CI/CD before Gate 2.
- Graceful draining claims, unless implemented and validated.
