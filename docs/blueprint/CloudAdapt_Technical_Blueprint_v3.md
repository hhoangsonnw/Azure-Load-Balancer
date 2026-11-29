# CloudAdapt

A Pluggable L7 Load-Balancing Testbed, Evaluated on Microsoft Azure.

## 01  /  Project charter

> SELF-DIRECTED, PHASED PROJECT  •  Phase 1 local ≈ 90 h  •  Phase 2 Azure ≈ 60 h  •  Phase 3 continues in later project courses

### The problem and value proposition

Equal traffic distribution is not necessarily equal work distribution. A backend serving expensive requests, running slowly or recovering from a failure may receive too much traffic even when other servers have spare capacity. A practical cloud architecture should balance performance, availability and cost, while remaining observable and reproducible.

Build a testbed for HTTP load-balancing policies, not a business application. Every policy plugs into one interface, synthetic workloads are seeded (short API calls, CPU-heavy processing, I/O waits, abrupt spikes, unhealthy instances), and every run is logged with its code version and configuration. The first custom policy is HALB (Hybrid Adaptive Load Balancer), a request-class-aware scoring heuristic. The core question is whether HALB beats the strongest simple baseline, Least Requests, not whether it beats Round Robin.

What is built versus what Azure provides: the student-built proxy routes requests, detects unhealthy workers and stops sending them traffic, and rediscovers replacements. Azure VM Scale Set automatic repair replaces or restarts the failed VM. The project measures both, but only the proxy logic is claimed as original work.

The 60-second story (demo order): mixed-load spike → HALB versus Least Requests → backend fault → traffic shifts away within seconds → Azure repair evidence minutes later → cost per million successful requests.

### Scope contract

| Phases 1–2 core (complete first) | Phase 3 and later (only after core passes) |
|---|---|
| Go proxy with six policies (Round Robin, smooth weighted RR, Least Requests, Least Response Time, power-of-two-choices, HALB); three Docker workers; health checks; metrics. | Azure CPU autoscaling and proxy-informed autoscaling (E09); short Application Gateway v2 and Front Door Standard runs (E10). |
| Azure VM Scale Set of three B2ats_v2 workers in East Asia within the 6 vCPU student quota; automatic repair drills; laptop proxy versus Standard Load Balancer; Terraform; reproducible tests. | Second proxy replica and an in-region proxy VM (needs spare quota), CI/CD, multi-region failover, more advanced adaptive controllers. |
| Prometheus and Grafana on the laptop, analysis notebook, ADRs, report, demo, public v0.1 and v0.2 releases. | Out of scope at every phase: ML, Kubernetes, production SLA, real financial data, full business application. |

### How to use this document

§02–§03: architecture, ADRs and build specification. §04–§05: routing algorithm and recovery. §06–§07: experiment design, measurement and research questions. §08: phase plan, budget and teardown. §09: learning order, portfolio, risks and scope gates. §10: sources. Terms in the glossary below are used with exactly these meanings.

### Glossary

| Term | Meaning in this document |
|---|---|
| HALB | Hybrid Adaptive Load Balancer: the custom policy in §04. Scores sampled workers on CPU, latency, active work and errors. |
| P2C | Power of two choices: pick two eligible workers at random and send the request to the one with fewer in-flight requests (how Envoy’s least-request policy works). |
| Request class | light, cpu or io, assigned from the request route by a fixed mapping. |
| Cost units | Relative work per request class (initially 1 / 4 / 2 for light / cpu / io), calibrated in pilot runs. |
| Calibrated concurrent capacity | Cost units a worker can hold in flight before its P95 rises sharply, measured in pilot runs. |
| Class reference latency | Typical healthy latency for a request class on an unloaded worker, measured in pilot runs and then frozen. |
| Pilot vs evaluation runs | Pilot runs tune settings; evaluation runs use frozen settings (same config_hash) and are the only runs used for claims. |
| Offered vs achieved load | Request rate k6 schedules versus the rate actually completed; dropped iterations are the gap. |
| Metric age / fallback | Seconds since a worker’s last CPU sample; above 6 s HALB falls back to Least Requests for that decision and counts it. |
| Config A–D | Ingress paths in §02: A custom proxy, B Standard Load Balancer, C Application Gateway, D Front Door. |
| ADR | Architecture Decision Record: a short note of one decision, its options and trade-offs (docs/adr/). |

> Status: design blueprint, not an implemented or benchmarked system. Direction is self-approved and may change through a new ADR. Azure facts were checked on 26 November 2026 against Microsoft documentation, and the subscription check (P0) was run on 27 November 2026; anything marked “to verify” must be confirmed in your own subscription before you rely on it.

## 02  /  Architecture and service selection

> Goal: understand the distinction between a routing algorithm and an entire cloud architecture.

### Deployment topology (separate experiment configurations)

| Config | Request path | What it measures |
|---|---|---|
| A | k6 + Go proxy (both on the laptop) → VMSS workers over NSG-restricted public IPs | Same-proxy algorithm effects with real Azure workers (Phase 2) |
| B | k6 (laptop) → Standard public Load Balancer → same worker pool | Regional L4 flow routing (Phase 2) |
| C | k6 (laptop) → Application Gateway Standard_v2 → same worker pool | Regional L7 managed delivery (Phase 3) |
| D | k6 (laptop) → Front Door Standard → public Standard LB origin → worker pool; workers validate X-Azure-FDID | Global edge entry with a single-region origin; whole-path effect (Phase 3) |

Use separate deployments or mutually exclusive endpoints; never send simultaneous benchmark traffic through competing paths to the same pool. Azure for Students restricts regions and sizes per subscription [15]. Checked on 27 November 2026: the “Allowed resource deployment regions” policy permits five regions, but only East Asia offers a size with quota (ADR-09), and the 6 vCPU cap allows three 2-vCPU workers and no proxy VM (ADR-04). The k6 client and proxy run on the laptop, so Azure results include the Vietnam-to-Hong-Kong round trip: compare policies only within one session, measure per-worker round-trip time in a pilot, and treat Azure runs as validation of local results (§06). Keep backend binary, VM size, count and workload seed constant. Front Door is not a direct per-worker routing baseline when it sees one regional origin. [1–4]

### vCPU ledger (6 vCPU regional quota; no quota increases on Azure for Students)

| Configuration | VMs (B2ats_v2 = 2 vCPU, 1 GiB RAM) | vCPU used / rule |
|---|---|---|
| Config A or B run | 3 workers (A: proxy and k6 on laptop; B: plus Standard LB) | 6 of 6: nothing else may run |
| E08 repair drill | 2 workers (proxy on laptop) | 4 of 6: leaves 2 vCPU for a Replace action (whether it is needed: to verify) |
| E09 autoscale (Phase 3) | Standard LB + 2→3 workers | 4–6 of 6; one scale-out step only |
| Never in Azure | Proxy VM with 3 workers, k6 client, Prometheus/Grafana VM, overprovisioned VMSS instances | Would exceed quota; a proxy VM fits only with 2 workers (Phase 3 variant) |

> Read on 27 November 2026 with az vm list-usage in East Asia: Total Regional vCPUs 6, Basv2 family 10 (B2ats_v2, B2als_v2), BS family 4 but B1s and B2s blocked. Other allowed regions block every size with quota. Recheck before each deployment [15, 17].

### Logical components and data paths

```text
A: k6 + proxy (laptop) ──> worker public IPs (NSG: client_ip_cidr)
B/C/D: k6 (laptop) ──> LB / App Gateway / Front Door ──> workers
                               ▼
        VMSS (3 × B2ats_v2, East Asia): worker-1 / worker-2 / worker-3
                               │
    /healthz  ──>  Application Health Extension ──> automatic repair
    /readyz   ──>  proxy health state (routing eligibility)
    /metrics + proxy metrics ──scrape──> Prometheus ──> Grafana (laptop)
    Azure Monitor + activity log ──> repair timeline, CPU credits
    Terraform roots: core / lb / appgw / fd  (separate state, separate destroy)
```

### Architecture decisions (initial ADRs)

| Decision | Rationale and trade-off |
|---|---|
| ADR-01: Go, not raw sockets | Use net/http/httputil.ReverseProxy; focus on scheduling instead of HTTP parsing. [5] |
| ADR-02: VMSS, not AKS | Native repair and scale support without cluster overhead; discovery is still required. |
| ADR-03: stateless workers | Any request can go to any worker; session state and database failover are excluded. |
| ADR-04: proxy on the laptop for Azure runs | The quota allows three 2-vCPU VMs, so no proxy VM. The same proxy binary runs beside k6 and every worker sees the same round trip. Cost: single point of failure and a path unlike a cloud deployment; an in-region proxy VM with 2 workers is a Phase 3 variant. |
| ADR-05: VMSS orchestration mode | Choose Flexible, or Uniform with overprovisioning disabled, in the first Azure session after confirming automatic-repair support for the mode (to verify). Uniform overprovisioning would breach the 6 vCPU quota. Discovery code and its Reader scope follow the chosen mode. |
| ADR-06: worker network and outbound | Since 31 March 2026 new VNets default to private subnets with no default outbound access [16]. Each worker gets a Standard public IP on its NIC, which also gives outbound access (no NAT Gateway); NSGs admit traffic only from client_ip_cidr and, later, managed ingress. Workers fetch a static Go binary from same-region Storage via cloud-init. Fallback: LB outbound rule or NAT Gateway (cost to verify). |
| ADR-07: monitoring on the laptop | A B2ats_v2 has 1 GiB RAM and the quota is fully used, so Prometheus and Grafana run locally and scrape worker /metrics through the NSG-restricted endpoints (synthetic data only). |
| ADR-08: multi-architecture builds | The M1 builds arm64; B2ats_v2 is x86-64 (AMD). Cross-compile GOOS=linux GOARCH=amd64 for Azure and build images with docker buildx for linux/amd64 and linux/arm64. |
| ADR-09: East Asia and B2ats_v2 | Only East Asia, of the five allowed regions, offers a size with quota. B2ats_v2 is \$0.0131/h (Linux, retail, 27 Nov 2026) against \$0.0526/h for B2als_v2 [22]; three workers use the whole 6 vCPU cap. Recheck before each deployment. |
| ADR-11: shared passive health (proposed) | Beneath all policies: temporary ejection after consecutive failed requests and a single recovery probe, kept apart from readiness; off unless configured; preceded by a forwarding deadline. ADR-10 and ADR-11 live in docs/adr. *(Direction approved, EV-59, EV-64, EV-67; final approval pending, OQ-49.)* |

## 03  /  Build specification

> Local Docker Compose first; Azure deployment only after the v0.1 local release (§08, Gate 1).

### Components and contracts

| Module | Implementation contract |
|---|---|
| workload API | GET /light (small fixed response), /cpu (bounded deterministic computation), /io (bounded simulated wait). Fixed payload sizes, request IDs; no sensitive data. |
| Backend health | /healthz = process liveness, the only signal Azure repair acts on. /readyz = ready for traffic, used only by the proxy; failing only /readyz never triggers Azure repair. /metrics = counters, CPU, request duration. Do not fail liveness merely because CPU is high. |
| Passive health | Per backend CLOSED / OPEN / HALF-OPEN from the outcomes of forwarded requests, independent of /readyz; effective eligibility is derived at selection from both; fail-open applies only to passive ejection; disabled when its configuration is absent; no retries (ADR-11). *(Direction approved, EV-59, EV-64; pending OQ-49.)* |
| Forwarding deadline | Every forwarded request has a configurable overall forwarding deadline, initially 15 s (provisional, not calibrated). Connection, request-read and response-header timeouts may end a request earlier, and each timer starts at its own point. The deadline bounds waiting on the backend, not the handler’s lifetime: a stalled client upload can last until the server read timeout. A response-header timeout, which starts only after the request has been sent, counts against the backend, which does not show that the backend read it; where responsibility cannot be established, including any deadline expiry before response headers (proposed), the result is neutral (ADR-11 §13). *(Deadline and these limits approved, EV-67, EV-70; attribution rules pending OQ-49.)* |
| Workload fault (testbed) | A second local fault beside the readiness flag: distinct idempotent signals switch a startup-configured profile (HTTP 500, or a fixed delay) on workload routes; /healthz and /readyz stay successful; no HTTP control; host-run termination behaviour does not change (ADR-11 §14). *(Profiles approved, EV-64; signal pair open, OQ-51.)* |
| Proxy router | Configurable policy interface Pick(requestClass, eligibleBackends) shared by all six policies; synchronized registry; per-backend HTTP transport and connection reuse. Identical binary in every config. |
| Telemetry | Reserve active work just before ReverseProxy.ServeHTTP; release it in a deferred call after ServeHTTP returns (after the body is copied; verify in the Go source), including error and cancel paths. Class EWMA latency with idle decay (§04), upstream errors, sampled CPU, metric age, fallback count. |
| Discovery | Static Docker addresses locally; Azure VMSS instance/NIC public-IP inventory via the Resource Manager API with a Reader-only service principal (secret outside git), using the API that matches ADR-05. Refresh ~10–15 s; retain last good snapshot on transient API error. |
| Build and bootstrap | Static Go binaries: arm64 for local Compose, amd64 for B2ats_v2 (ADR-08). On Azure, cloud-init downloads the worker binary from same-region Storage and runs it under systemd (ADR-06); no container registry or package installs at boot. |
| Monitor | Prometheus and Grafana run on the laptop (ADR-07), scrape worker endpoints restricted to client_ip_cidr and plot request rate, latency, errors, routing decisions, fallback rate, backend state and event markers. |

### Repository skeleton

```text
cmd/proxy/              cmd/worker/
internal/router/        internal/health/       internal/discovery/
internal/metrics/       config/                deploy/compose.yaml
infra/terraform/core/   infra/terraform/lb/    infra/terraform/appgw/   infra/terraform/fd/
experiments/k6/         experiments/analysis/  observability/
results/                docs/adr/              Makefile  (make lab)
```

### Security and operational guardrails

- Workers have public IPs (ADR-06), so NSGs are the access control: allow the worker port, metrics and SSH only from client_ip_cidr and the AzureLoadBalancer probe tag; in Phase 3 also from the Application Gateway subnet or AzureFrontDoor.Backend. An Application Gateway v2 subnet needs inbound GatewayManager on ports 65200–65535 (to verify). Refresh the client_ip_cidr variable each session: a changing or shared home IP breaks the allowlist. SSH keys only; no paid Bastion.
- Use TLS for public endpoints, explicit timeouts and request size limits. Front Door Standard has no Private Link, so its origin is public: restrict it with the AzureFrontDoor.Backend service tag and validate X-Azure-FDID in a worker middleware. That middleware is compiled into every config and enforcing only in config D, so worker code is identical across configs. [6]
- Never commit credentials or Terraform state: each root keeps local state outside git (.gitignore). Use least privilege, tagged dedicated resource groups and limited test traffic against resources you own. No public fault-injection or workload-control endpoints.

## 04  /  Hybrid adaptive routing (HALB)

> HALB = Hybrid Adaptive Load Balancer. Candidate heuristic, not a claim of research novelty; compared against established policies, with Least Requests as the main baseline.

### Candidate selection, scoring and normalization

For each request of class r, sample two distinct eligible workers at random (power of two choices), compute Sᵢ(r,t) = wC·Cᵢ + wL·Lᵢ,r + wA·Aᵢ + wE·Eᵢ for both, and choose the lower score. Sampling two candidates stops all requests piling onto one worker between metric updates (herding). Weights sum to 1; every term lies in [0,1).

| Term | Initial implementation |
|---|---|
| C — CPU | Recent CPU utilization / 100, measured against effective CPU capacity (capped just below 1). |
| L — latency | f(class EWMA / class reference latency), where f(x) = x / (1 + x). Soft saturation keeps overloaded workers distinguishable instead of all clamping to 1. If a worker gets no samples for 10 s, its EWMA moves halfway toward the class reference every 10 s, so an idle worker is not locked out. |
| A — active work | f(active cost units / calibrated concurrent capacity). Reserve work at dispatch, release after the response body is copied (§03). |
| E — errors | f(EWMA of upstream errors/timeouts / 0.05); excludes deliberate client 4xx. New workers start with conservative defaults. Proposed change (OQ-46, ADR-11 §9): no estimate until the first sample and after 10 s without one, and the term is omitted for a choice where either candidate has none. |

### Initial weight profiles (C / L / A / E)

| Request class | Weights | Why |
|---|---|---|
| Light | 0.20 / 0.40 / 0.25 / 0.15 | Response time and queue pressure |
| CPU | 0.55 / 0.15 / 0.20 / 0.10 | CPU saturation matters most |
| I/O | 0.10 / 0.45 / 0.30 / 0.15 | Latency and concurrency pressure |
| Degraded mode | Class weights unchanged; score × (1 + 2·Eᵢ) | Penalises failing workers without making the healthy workers less load-sensitive |

Classify using a configured route-to-class mapping (no ML). Use initial relative work units 1/4/2 for light/CPU/I/O, then calibrate. Smooth observations with EWMA: new = 0.2 × sample + 0.8 × old. Sample CPU every 2 s. Degraded mode is evaluated every 5 s: it switches on when the pool error EWMA exceeds 5% for two consecutive intervals and off after three consecutive intervals below 2%; the switch is immediate, with no partial blending. These are tunable pilot settings, not validated constants.

### Baseline policies

RR cycles over eligible workers; smooth weighted RR uses fixed capacity weights; Least Requests picks the fewest in-flight requests (rotating ties); Least Response Time picks the lowest smoothed latency, active requests breaking ties; P2C samples two workers and picks the one with fewer in-flight requests, as Envoy’s least-request policy does (Envoy’s default is round robin) [7, 21]. All policies share health eligibility (readiness and, when configured, passive health, ADR-11), connection settings and the same pilot tuning budget (e.g. LRT’s EWMA factor is swept on the pilots used for HALB). Least Response Time keeps its definition; a separately named variant with bounded periodic remeasurement, compared with idle decay, may be added if it meets a criterion, with its parameters and evaluation budget, fixed before any formal result is examined; it is evaluated with the factor 0.2 and, if included, runs the same scenarios as Least Response Time without replacing it (EV-64, EV-67; criterion pending OQ-48).

Prior work: Prequal selects servers on requests-in-flight and latency, not CPU, and in its testbed outperformed every linear combination of those two signals [23]. That setting (a large multi-tenant fleet with active probing) differs from this one, so it does not predict the H1 result, but a null H1 is plausible.

### Stability and fairness

Exclude unhealthy, draining or undiscovered instances. If a worker’s CPU data is older than 6 s, fall back to Least Requests for that decision and count it. Overloaded workers report slowly, so fallbacks cluster when HALB matters most: report the fallback rate and flag runs above 5% of decisions. Rotate ties; HALB ramps new or recovered workers over ~30 s, and the other policies select as ordinary (EV-67, EV-70). No retries of non-idempotent requests; disable automatic retries. No eligible worker → HTTP 503. RQ2 ablations: full HALB vs fixed weights, vs no request classes, vs minimum over all workers instead of P2C, and error awareness on/off × passive ejection on/off (EV-64). [5, 7]

Passive ejection decides whether a worker may receive normal traffic; HALB’s error term E only changes the preference among eligible workers, and both read one outcome classification (ADR-11 §9). After a readiness recovery or a successful passive-health probe HALB ramps the worker with the same ~30 s mechanism; the five baselines select as ordinary. *(Approved, EV-64, EV-67; other passive-health rules pending OQ-49.)*

## 05  /  Reliability and scaling

> Separate fast data-plane failover (the proxy’s work) from slower cloud infrastructure repair (Azure’s work).

### Routing and recovery sequence

| Phase | Expected behaviour / validation |
|---|---|
| 1. Failure | Inject a bounded fault that makes /healthz fail: stop the worker process with systemd auto-restart disabled for the drill. The worker's private fault flag fails only /readyz: it tests proxy isolation but will not trigger Azure repair. Log the UTC timestamp. |
| 2. Detection | Proxy probes /readyz every 2 s, 1 s timeout, 2 consecutive failures. Target ≤5 s under normal probe scheduling. |
| 3. Isolation | Exclude backend from new routing immediately; in-flight requests can still fail. Record last new assignment and first healthy response. |
| 4. Repair | The Application Health Extension is the scale set’s single health source (the Standard LB keeps its own routing probe) and checks /healthz. Automatic repair applies the configured action: Replace (default), Reimage or Restart. It waits for the grace period (default 10 min, allowed 10–90 min), which also applies to new and replacement instances; below 20 instances it repairs one instance at a time. Repeated failed repairs suspend the policy, so check serviceState after every drill. [8–9] |
| 5. Rediscovery | Reconcile registry with Azure inventory; identify replacement by instance identity and address. Require two successful readiness checks; HALB slow-starts the traffic (EV-67, EV-70). |
| 6. Recovery | Measure fault-to-restored-capacity and report VMSS activity log evidence; confirm the bootstrap (ADR-06) restores the worker without manual action. Run drills with 2 workers (§02 ledger); aim for at least 3 drills per session and report them descriptively. |

Passive health (when configured) acts beside this sequence: repeated failed requests eject a backend for a fixed cooldown, then one probe request decides recovery; readiness exclusion always applies (ADR-11). *(Direction approved, EV-59, EV-64; pending OQ-49.)*

### Autoscaling extension (Phase 3)

Run only on config B so that the pool scales between 2 and 3 B2ats_v2 workers within the 6 vCPU quota. Pilot an Azure Monitor rule: average CPU >70% over 5 minutes → add 1; <30% over 10 minutes → remove 1; cooldown 5 minutes. Verify supported evaluation windows and quota before use [10]. B-series CPU credits distort CPU-based scaling, so log credit state in every scaling run. Keep autoscale off for algorithm experiments. Measure time from sustained demand to a new ready instance and the cost of extra capacity. Graduation-project extension: feed HALB’s load signal into a custom-metric rule and compare it with CPU-only scaling.

Scale-in can terminate active work: do not claim graceful draining unless implemented and validated. Use idempotent synthetic requests and report interrupted requests. If needed, add termination notification and drain handling as an extension.

### Acceptance tests

- Health-state unit tests: healthy → unhealthy → recovering → healthy; stale metrics, idle-worker decay and empty pool return deterministic outcomes.
- Failure drill at offered load below surviving capacity: target ≥99% successful requests over the declared measurement window; report detection and loss during the transient separately.
- Repair drill: the fault must fail /healthz; record grace period, repair action and serviceState, and take repair evidence from the activity log, not from a Docker restart. Single custom proxy failure remains outside core recovery scope.
- Passive health: deterministic fake-clock and concurrency tests of the ADR-11 state machine and outcome classification, and real-server tests of the forwarding deadline. *(Direction approved, EV-59, EV-64; pending OQ-49.)*

## 06  /  Controlled experiments

> Algorithm comparison runs locally first; Azure validates selected scenarios; managed ingress paths are compared as architectures, not as equivalent algorithms.

### Test matrix

| ID / scenario | Where, method and comparison |
|---|---|
| E01 steady / E02 ramp | Local. Use pilot to find sustainable RR capacity; steady load at ~50%; step through rates to saturation; all six policies. E01 is repeated on Azure (configs A and B) as validation. |
| E03 spike | Local. Step 40% → 90% → 40% of pilot capacity; measure tail latency and failures; all six policies. |
| E04 mixed work | Local. 70% light / 20% CPU / 10% I/O; same seeded sequence across policies. |
| E05 unequal capacity (H1) | Local only. E04 mix; one worker limited with docker --cpus to half the CPU of the others, all on pinned cores; log limits and capacity calibration. Pre-registered primary test (§07). Passive health on, identical for both compared policies; events recorded for every run; if ejection affects E05, matched runs with it off for HALB and Least Requests, primary results kept and qualified (EV-67). |
| E06 slowdown | Local, then Azure validation. Add fixed server-side delay to one worker; measure traffic shift and tail latency. |
| E07 failure | Local, then Azure validation. Stop one backend at load below two-worker capacity; compare detection and failover across policies. |
| E08 repair | Azure only, 2 workers (proxy on laptop). Fault fails /healthz; at least 3 drills in one session; descriptive timings. |
| E09 autoscale | Phase 3, config B only. Fixed pool versus Azure CPU autoscale; later, proxy-informed autoscale. |
| E10 managed ingress | Phase 2: proxy (A) versus Standard LB (B). Phase 3: short Application Gateway (C) and Front Door (D) runs; same origin pool and request mix. |

### Protocol

Pilot: 30–60 s warm-up, then runs with at least 100 requests above their P99 (≥10,000 successful requests). Pilot run-to-run variance sets the number of evaluation runs: at least 5 paired runs for H1, more if pilot spread exceeds the 10% effect tested. Randomize policy order within blocks, reset worker state, and record seed, offered arrival rate, connection settings, policy, CPU limits, VM sizes and versions. Use k6 constant-arrival-rate for steady loads and ramping-arrival-rate for spikes; distinguish offered from achieved load. [11]

Local isolation: fix and record Docker Desktop’s CPU and memory. Pin containers to separate cores with --cpuset-cpus (e.g. k6 two cores, proxy one, each worker one, monitoring the rest). A run is invalid if generator CPU exceeds 80% or dropped iterations exceed 1%.

Failure-handling pilots are staged: preliminary load characterization, deterministic tests, screening on three baselines (burst and isolated-error tests on Round Robin and Least Requests only, EV-70), selection on separate pilot data, an integrated check on all policies, then the freeze (docs/research/2026-11-29-pb50-pilot-plan.md). The failure scenarios PF1 and PF2, with the mechanism off too, and the all-failing PF5 use a fixed duration and offered rate instead of the 10,000-success rule. Primary evaluation runs have passive health on with identical settings for every applicable policy. *(Approved, EV-64, EV-67; selection rule pending OQ-47.)*

Tuning discipline: choose settings from pilot runs only and freeze them (config_hash) before evaluation runs; give baselines the same tuning budget; never tune on evaluation data. Report all completed trials, including negative results. Declared ablation and matched passive-off configurations are frozen with the primary one, each with its own hash (proposed, OQ-49).

Azure validation: only E01, E06, E07 and the E08 drills run on Azure. B-series VMs are burstable, so E04 and E05 stay local and each Azure run logs the CPU-credit metric (name and B2ats_v2 credit rules to verify); a run where any worker exhausts credits is invalid. Azure validates a local result when the policies’ ranking by median P95 and the direction of the HALB-versus-Least-Requests difference match; absolute latencies are not compared, because the laptop client adds internet latency.

### Comparison fairness

Separate L4 flow hashing from L7 request scheduling; test fixed connection reuse and a many-connection variant. Same worker binary in every config (X-Azure-FDID enforced only in D). Align protocol/TLS and document differences. Front Door caching off. One-region edge tests say nothing about global failover. [1–4]

## 07  /  Measurement and interpretation

> Collect raw data and make claims only after repeatable evidence; one confirmatory test, everything else exploratory.

| Metric | Definition and interpretation |
|---|---|
| Throughput | Successful requests / measured seconds; show offered rate and achieved rate. |
| Latency | Client end-to-end P50, P95, P99 and mean; errors/timeouts reported separately. Never average percentiles or hide failed traffic. |
| Success rate | Successful HTTP responses / attempted requests; separately report k6 dropped iterations and scheduled demand. |
| Utilization imbalance | Std. deviation of backend CPU or capacity-normalized active work; lower imbalance alone does not mean lower latency. |
| Fallback rate | Share of HALB decisions that used the Least Requests fallback because CPU data was stale (§04). |
| Recovery | Detection, failover (last bad assignment) and repair (restored capacity), each measured from fault time; record grace period, repair action, serviceState. In E07, detection (detection_s) is the exclusion by active readiness; passive ejection and effective routing exclusion are recorded separately from state changes, never from the last failed request (EV-70; definitions in ADR-11 §8, pending OQ-49). |
| Cost efficiency | Attributable compute, ingress, network, IP and monitoring cost per 1,000,000 successful requests. |
| Proxy overhead | Direct worker vs one-worker proxy under identical load; proxy CPU, memory and throughput. |

### Research questions, scenarios and tests

| Research question | Scenarios and configs | Primary metric and test |
|---|---|---|
| RQ1: Does HALB beat the strongest simple baseline under unequal capacity? | E05 local (primary); E04 exploratory | H1 (pre-registered): HALB’s median paired P95 ≥10% below Least Requests over ≥5 paired runs; success rate within 0.5 pp. Other baselines exploratory. |
| RQ2: Which HALB components add value? | E04, E05 local | Paired P95 of the §04 ablations; descriptive. |
| RQ3: How long do detection and repair take? | E07 local and Azure; E08 Azure | Recovery times from ≥3 drills; descriptive. |
| RQ4: What trade-offs arise across ingress paths? | E10: A vs B (Phase 2); C, D (Phase 3) | P95, success rate, cost per million successes; architecture comparison, not algorithm ranking. |
| RQ5 (Phase 3): Does autoscaling lower cost per success at equal quality? | E09 on config B | Cost per million successes and P95: fixed vs CPU vs proxy-informed autoscale. |

Only H1 is confirmatory; all else is exploratory and reported in full, so no effect is “found” by searching dozens of scenario–policy cells. A null or negative H1 is a valid result: investigate when Least Requests wins.

### Analysis and result schema

Per scenario and policy, report every run’s paired difference against Least Requests, with median, range and n; bootstrap intervals are descriptive only below 10 runs. Report effect sizes; include all runs. Invalid runs (predeclared): generator CPU >80%, dropped iterations >1%, exhausted CPU credits, misconfiguration or missing telemetry; log each exclusion and reason. Python/pandas for analysis.

> CSV fields: run_id, utc_start, location, scenario, seed, policy, ingress, cpu_limits, offered_rps, attempts, successes, dropped, p50_ms, p95_ms, p99_ms, cpu_sd, fallback_rate, credits_min, detection_s, repair_s, cost_usd, run_valid, invalid_reason, git_commit, config_hash. Keep raw k6 outputs and event logs.

Each run also keeps a structured event file, results/raw/<run_id>/events.jsonl (ejections, blocked ejections, probes, recoveries, fail-open changes, readiness changes and the fault injected and cleared times, with backend and cause); time to ejection and time to return are measured from those fault times; the CSV fields do not change. In the CSV, a value that could not be measured is unavailable, a field with no meaning for the run is not_applicable, and a measured zero is 0 (EV-67). *(Event direction approved, EV-59, EV-64; format and coverage pending OQ-49.)*

## 08  /  Phase plan and Azure budget

> About 150 core hours at 7–8 h/week (≈ 20 weeks); no fixed deadline. Each phase ends with a public release, so the project is usable even if later phases slip.

| Step / hours | Milestone and exit criteria |
|---|---|
| P0 / 1 (done 27 Nov 2026) | Subscription check: five allowed regions, only East Asia has a usable size; 6 vCPU cap; B2ats_v2 created and deleted there; prices read. Open for P2.1: budget alert, a worker fetching a file from same-region Storage, residual-resource check. |
| P1.1 / 24 | Proxy + three local workers, Round Robin, health checks, Compose; integration tests. Exit: requests flow through the proxy and a stopped worker is excluded. |
| P1.2 / 15 | Weighted RR, Least Requests, Least Response Time, P2C; learn k6; Docker CPU pinning; repeatable pilot. |
| P1.3 / 20 | HALB (P2C sampling, soft normalization, idle decay, degraded mode); learn Prometheus/Grafana locally; fixed-seed benchmark. |
| P1.4 / 25 | E01–E07 local evaluation runs, RQ2 ablations, analysis notebook. |
| P1.5 / 6 | v0.1 release: README, make lab, dataset, write-up. Phase 1 total: 90 h (≈ 12 weeks). |
| P2.1 / 38 | Learn Terraform; core root (VNet, subnet, NSGs, worker public IPs), VMSS per ADR-05, Resource Manager discovery from the laptop, Standard LB, bootstrap per ADR-06. |
| P2.2 / 8 | E08 repair drills (≥3), Azure validation of E01, E06, E07, configs A vs B. |
| P2.3 / 14 | Analysis, v0.2 release, teardown verification. Phase 2 total: 60 h (≈ 8 weeks). |
| P3 / open | Later project courses and graduation project: E10 Application Gateway and Front Door runs, E09 autoscaling, in-region proxy VM, proxy HA, multi-region. |

### Planning allocation (USD; Azure for Students \$100 credit for 12 months; not a quotation)

| Budget category | Limit | Control |
|---|---|---|
| Compute / VMSS (3 × B2ats_v2) | 15 | \$0.0131/h each (≈ \$0.039/h for three). Free hours are per VM size (750 h each for B1s, B2pts v2, B2ats v2: to verify) |
| Standard LB + public IPs | 10 | LB rules and four Standard public IPs bill hourly, partial hours as full hours; destroy after each session |
| Outbound data / ADR-06 fallback | 5 | Only if the ADR-06 fallback is needed (to verify) |
| Storage / monitoring | 5 | Bootstrap binaries, activity logs; short retention |
| Application Gateway (Phase 3) | 5 | ≈ \$0.246/h + \$0.008 per capacity-unit-hour (East US example); partial hours billed in full |
| Front Door (Phase 3) | 5 | Standard \$35/month, hourly; caching off |
| Test client resources | 0 | k6 runs on the laptop |
| Contingency | 30 | Do not spend without review |
| Reserve for later courses | 25 | Untouched until the graduation project |
| Total credit / spend ceiling excluding reserve | 100 / 75 | Review at \$50 spend; Phase 3 ingress only after Gate 2 (§09) |

> Before every apply, check region, SKU, quota, VM hours, fixed ingress fees, data, disks, IPs, egress and logs in the Pricing Calculator [12]. Fixed billing persists while resources exist; deallocating a VM is not full cleanup. Teardown checklist: terraform destroy in each root used (fd, appgw, lb, then core); check for residual disks, public IPs, NICs and NAT gateways; review Cost Management weekly. Budget alerts at 50/75/90% do not cap consumption. The credit expires after 12 months, probably before the graduation project: check renewal (to verify) and keep everything runnable locally. [12–14, 18–20]

## 09  /  Study and research checklist

> Learn one new tool per milestone: k6 (P1.2) → Prometheus/Grafana (P1.3) → Terraform (P2.1). Check versions and regional availability when deploying.

### Study order and questions to investigate

| Learn | Questions to answer before implementation |
|---|---|
| Networking / Go | What distinguishes TCP flows from HTTP requests? How do keep-alive, timeouts and reverse proxies affect routing? When does ReverseProxy.ServeHTTP return? |
| Scheduling | How do RR, weighted RR, least requests, P2C and latency policies behave under unequal service times? Why do delayed metrics cause herding and oscillation? |
| Measurement | What are tail latency, offered load, dropped iterations and confounding factors? How can ablation isolate the proposed contribution? |
| Statistics | What is a paired comparison? Why pre-register one test? How does pilot variance set the number of runs? Why are bootstrap intervals only descriptive at small n? |
| Azure | How do VMSS orchestration modes, discovery, application health, repair grace and the 6 vCPU quota interact? How do instance public IPs and NSGs replace default outbound access? What failure domains remain? |
| Operations | How do Terraform roots, state, secrets, metrics and cost attribution support reproducibility and clean teardown? |

### Portfolio and demo checklist

Repository with tests and a one-command make lab quick start; multi-architecture images; Terraform roots with documented inputs and teardown; Grafana export; raw and processed datasets published openly; C4 context/container and deployment diagrams; failure sequence diagram; ADRs; report with limitations; short screen-recorded demo; v0.1 and v0.2 releases with a public write-up (working title: “When does Least Requests beat my heuristic?”). Demo order as in §01; use recorded Azure events if live repair is too slow.

### Risk register and scope gates

| Risk | Likelihood | Impact | Mitigation |
|---|---|---|---|
| Overrun stalls the project before any release | High | High | Phased releases; v0.1 is local-only and needs no Azure spend |
| Quota blocks the topology | High | High | vCPU ledger (§02); ADR-04, 05, 09; E09 deferred to Phase 3 |
| No outbound access breaks bootstrap and repair | Medium | High | ADR-06 public IPs and Storage bootstrap; tested at P2.1 |
| Home IP change breaks NSG allowlist | Medium | Medium | Refresh client_ip_cidr each session; fail closed |
| Burstable throttling corrupts Azure results | High | Medium | CPU-heavy scenarios local only; credit state logged; invalid-run rule |
| H1 null or lost in noise | Medium | Medium | Run count from pilot variance; one pre-registered test; publish null results |
| HALB herding or lockout | Medium | Medium | P2C sampling, idle decay, fallback rate reported |
| Residual resources or credit expiry | Medium | High | Separate Terraform roots; teardown checklist; weekly cost review; local fallback |

Gate 1: no Azure spend before the v0.1 local release (P0 is done). Gate 2: no Phase 3 ingress before E08 and the Azure validation runs are complete and spend is below \$50. Do not present a single-proxy, single-region prototype as production high availability.

## 10  /  Reference links

> Official documentation, pricing pages and primary sources; [1]–[14] from the original blueprint, [15]–[22] added during review; all checked 26 November 2026.

- [1] [Azure architecture — load balancing choices](https://learn.microsoft.com/azure/architecture/guide/technology-choices/load-balancing-overview)
- [2] [Standard Load Balancer distribution](https://learn.microsoft.com/azure/load-balancer/distribution-mode-concepts)
- [3] [Application Gateway operation](https://learn.microsoft.com/azure/application-gateway/how-application-gateway-works)
- [4] [Front Door origin routing](https://learn.microsoft.com/azure/frontdoor/routing-methods)
- [5] [Go reverse proxy reference](https://pkg.go.dev/net/http/httputil)
- [6] [Front Door origin security](https://learn.microsoft.com/azure/frontdoor/origin-security)
- [7] [Envoy load balancers (default round robin; least request uses P2C)](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/upstream/load_balancing/load_balancers.html)
- [8] [VMSS automatic instance repair](https://learn.microsoft.com/azure/virtual-machine-scale-sets/virtual-machine-scale-sets-automatic-instance-repairs)
- [9] [VMSS application health extension](https://learn.microsoft.com/azure/virtual-machine-scale-sets/virtual-machine-scale-sets-health-extension)
- [10] [Azure autoscale settings](https://learn.microsoft.com/azure/azure-monitor/autoscale/autoscale-understanding-settings)
- [11] [k6 arrival rate and dropped iterations](https://grafana.com/docs/k6/latest/using-k6/scenarios/executors/constant-arrival-rate/) | [Dropped iterations](https://grafana.com/docs/k6/latest/using-k6/scenarios/concepts/dropped-iterations/)
- [12] [Azure pricing calculator](https://azure.microsoft.com/en-us/pricing/calculator/)
- [13] [Azure Front Door pricing](https://azure.microsoft.com/en-us/pricing/details/frontdoor/) | [Application Gateway pricing](https://azure.microsoft.com/en-us/pricing/details/application-gateway/)
- [14] [Azure budgets and alerts](https://learn.microsoft.com/azure/cost-management/tutorial-acm-create-budgets)
- [15] [Azure for Students offer](https://azure.microsoft.com/en-gb/offers/ms-azr-0170p/) | [Student quota and region restrictions (Microsoft Q&A)](https://learn.microsoft.com/en-us/answers/questions/5860885/not-available-for-subscription)
- [16] [Default outbound access and private subnets](https://learn.microsoft.com/azure/virtual-network/ip-services/default-outbound-access)
- [17] [Azure subscription and service limits](https://learn.microsoft.com/azure/azure-subscription-service-limits)
- [18] [Understanding Application Gateway pricing](https://learn.microsoft.com/azure/application-gateway/understanding-pricing)
- [19] [Understand Azure Front Door billing](https://learn.microsoft.com/azure/frontdoor/billing)
- [20] [Load Balancer pricing](https://azure.microsoft.com/pricing/details/load-balancer/)
- [21] [Mitzenmacher, “The Power of Two Choices in Randomized Load Balancing” (IEEE TPDS, 2001)](https://doi.org/10.1109/71.963420)
- [22] [Azure Retail Prices API (used for the 27 November 2026 prices)](https://learn.microsoft.com/rest/api/cost-management/retail-prices/azure-retail-prices)
- [23] [Wydrowski et al., “Load is not what you should balance: Introducing Prequal” (NSDI 2024)](https://www.usenix.org/system/files/nsdi24-wydrowski.pdf)

### Additional research tasks

Search Google Scholar or IEEE Xplore for “adaptive load balancing HTTP request scheduling”, “heterogeneous server load balancing”, “latency aware load balancing EWMA”, “power of two choices load balancing” and “cloud autoscaling tail latency cost”. Build a literature table: publication, method, baseline, workload, metrics, limitations and relevance. Do not claim novelty until this review is complete.

> Next steps: P0 is done (§08); write ADR-01 to ADR-09, build P1.1 locally and execute the E01 pilot. The project is ready to start; implementation and evidence collection are still pending.
