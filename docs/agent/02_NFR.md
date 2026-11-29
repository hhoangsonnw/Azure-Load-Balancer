# 02 Non-functional requirements

Hard constraints and quality targets. Each has a measurable target, how it is checked, and its
source. Values come from blueprint v3; "pilot setting" means tunable before freezing, never after.
Do not change a value here without the owner's approval and an EV entry.

## Measurement validity
| ID | Requirement | Target | Checked by | Source |
|---|---|---|---|---|
| NFR-01 | Load generator must not distort results | k6 process CPU ≤ 80%; dropped iterations ≤ 1% of scheduled; otherwise run_valid = false with reason | Run record fields (AC-18) | §06, §07 |
| NFR-02 | Runs are long enough | 30–60 s warm-up excluded; ≥ 10,000 successful requests (≥ 100 above P99) per pilot run. Exception (EV-64): a deliberately all-failing run uses a fixed observation duration and offered rate, and reports success-only metrics as unavailable, never 0; NFR-01 still applies | Run record attempts/successes; AC-47 | §06 |
| NFR-03 | Every run is reproducible | Run record has all §07 CSV fields incl. seed, git_commit, config_hash; raw k6 output and event log kept; with passive health configured, its event file too (NFR-28; EV-59, EV-64) | AC-17, AC-46 | §07 |
| NFR-04 | No tuning on evaluation data | Evaluation runs use one frozen config_hash chosen from pilots; baselines get the same tuning budget | AC-27, EV entry for freeze | §06 |
| NFR-05 | Fair, ordered comparisons | Policy order randomized within blocks; worker state reset between runs; same seeded request sequence across policies | AC-28 | §06 |
| NFR-06 | Local isolation | Docker Desktop CPU and memory fixed and recorded; containers pinned with `--cpuset-cpus` | AC-16 | §06 |
| NFR-07 | Azure results are validation only | Policies compared within one session; per-worker RTT measured in a pilot; ranking and direction compared with local, not absolute latency | AC-40 | §02, §06 |
| NFR-08 | Burstable CPU does not corrupt Azure runs | CPU-credit metric logged per Azure run; run invalid if any worker exhausts credits; E04/E05 local only | AC-40 | §06 |

## Reliability and routing behaviour
| ID | Requirement | Target | Checked by | Source |
|---|---|---|---|---|
| NFR-09 | Fast failure detection | Proxy probes /readyz every 2 s, 1 s timeout, unhealthy after 2 consecutive failures; detection ≤ 5 s | AC-08, AC-09 | §05 |
| NFR-10 | Failover keeps service | Offered load below surviving capacity: ≥ 99% successful requests over the measurement window; transient loss reported separately | AC-30 | §05 |
| NFR-11 | Safe request handling | No automatic retries; no eligible worker → HTTP 503 for a request that reaches backend selection (unmapped 404, oversize 413 and an unreadable chunked body 400 are decided first); explicit timeouts and request-size limits | AC-10 | §03, §04 |
| NFR-12 | Liveness means process alive | /healthz fails only when the process cannot serve; never because CPU is high. /readyz alone controls active readiness; configured passive health may additionally exclude an actively ready backend, under the fail-open and probation rules of ADR-11 §4, and never overrides readiness (NFR-27; approved in principle, EV-64; final with OQ-49) | AC-05, AC-43 | §03, ADR-11 |
| NFR-13 | Gentle rejoin | Recovered or new worker needs 2 successful readiness checks, then ramps traffic over ~30 s (pilot setting) | AC-25 | §04, §05 |
| NFR-14 | Correct active-work accounting | Reserved just before ReverseProxy.ServeHTTP, released in a deferred call after it returns, on success, error and cancel paths | AC-11 | §03 |
| NFR-15 | Stale-metric safety | CPU data older than 6 s → Least Requests for that decision, counted; runs with fallback > 5% of decisions flagged | AC-23 | §04 |
| NFR-27 | Independent health dimensions | Readiness and passive health are separate states that never write each other; effective eligibility is derived; fail-open applies only to passive ejection, and sends a second request to a backend in probation only under the one exception of ADR-11 §4; with the configuration absent, selection is unchanged (EV-59, EV-64; final with OQ-49) | AC-43, AC-44, AC-45 | ADR-11 |
| NFR-29 | Bounded backend wait | Every forwarded request has a configurable upstream forwarding deadline, default 15 s; existing timeouts unchanged; it bounds waiting on the backend, not the handler's lifetime, which client stalls extend to the server read and write timeouts (EV-64; final with OQ-49) | AC-51 | ADR-11 §13 |
| NFR-28 | Passive-health evidence | Every ejection, blocked ejection, probe, recovery and fail-open change is recorded with time, backend and cause, together with the fault injected and cleared times, in a per-run event file (fail-open events and fault times approved, EV-64; format with OQ-49) | AC-46, AC-50 | ADR-11, §07 |

## Security
| ID | Requirement | Target | Checked by | Source |
|---|---|---|---|---|
| NFR-16 | Network exposure is minimal | NSGs admit worker port, metrics and SSH only from `client_ip_cidr` and the AzureLoadBalancer probe tag (Phase 3: App Gateway subnet / AzureFrontDoor.Backend) | AC-34 (plan review) | §03 |
| NFR-17 | No secrets in git | Credentials, `.env`, `*.tfvars`, Terraform state never committed; SSH keys only; Reader-only service principal for discovery | `.gitignore` (AC-02), AC-34, AC-36 | §03 |
| NFR-18 | No public control surface | No public fault-injection or workload-control endpoint; fault flags are reachable only locally (including the workload fault flag, EV-64) | AC-05, AC-46 | §03 |

## Cost, quota and gates
| ID | Requirement | Target | Checked by | Source |
|---|---|---|---|---|
| NFR-19 | Spend ceiling | ≤ $75 total spend; $25 reserve untouched; review at $50; budget alerts at 50/75/90% | AC-37, weekly cost review | §08 |
| NFR-20 | Quota and region | ≤ 6 vCPU in East Asia; B2ats_v2 only; ≤ 3 workers; no proxy VM alongside 3 workers; no VMSS overprovisioning | AC-34 | §02, ADR-04, ADR-05, ADR-09 |
| NFR-21 | Phase gates | Gate 1: no Azure spend before v0.1. Gate 2: no Phase 3 ingress before E08 + Azure validation done and spend < $50 | Current State phase check | §09 |
| NFR-22 | Clean teardown | After every Azure session: destroy roots in order fd → appgw → lb → core; no residual disks, public IPs, NICs or NAT gateways | AC-38 | §08 |

## Build and code quality
| ID | Requirement | Target | Checked by | Source |
|---|---|---|---|---|
| NFR-23 | Done rule | Items that change code: tests added or updated; `gofmt -l .` empty; `go vet ./...` and `go test ./...` pass. Documents-only items: trace check and review | AC-02 (`make check`) | OR-06 |
| NFR-24 | Dependencies | Standard library + `prometheus/client_golang` and the modules it requires; others need owner approval | AC-02 (direct module list) | OR-02 |
| NFR-25 | Builds | Static binaries: linux/arm64 (local), linux/amd64 (Azure); multi-arch images via buildx | AC-06, AC-35 | ADR-08 |
| NFR-26 | Identical binaries | Same proxy and worker binary in every config; X-Azure-FDID check compiled in, enforcing only in config D | AC-35 | §03, §06 |
