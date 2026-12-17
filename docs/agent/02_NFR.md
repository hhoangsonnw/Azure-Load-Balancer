# 02 Non-functional requirements

Hard constraints and quality targets. Each has a measurable target, how it is checked, and its
source. Values come from blueprint v3; "pilot setting" means tunable before freezing, never after.
Do not change a value here without the owner's approval and an EV entry.

## Measurement validity
| ID | Requirement | Target | Checked by | Source |
|---|---|---|---|---|
| NFR-01 | Load generator must not distort results | k6 process CPU ≤ 80%; dropped iterations ≤ 1% of scheduled; otherwise run_valid = false with reason | Run record fields (AC-18) | §06, §07 |
| NFR-02 | Runs are long enough | 30–60 s warm-up excluded; ≥ 10,000 successful requests (≥ 100 above P99) per pilot run. Exceptions (approved EV-64, EV-67): pilot scenarios PF1 and PF2, every configuration including mechanism off and every policy, and deliberately all-failing PF5 use a fixed observation duration and offered rate instead; success-only metrics with no successful request are unavailable, never 0; PF5 records scheduled and completed iterations, failures, dropped iterations, ejections, probe results, fail-open events and time in each state; NFR-01 still applies | Run record attempts/successes; AC-47 | §06 |
| NFR-03 | Every run is reproducible | Run record has all §07 CSV fields incl. seed, git_commit, config_hash; raw k6 output and event log kept; every run also keeps the event file of NFR-28 (direction approved EV-59, EV-64; format and coverage approved EV-77) | AC-17, AC-46 | §07 |
| NFR-04 | No tuning on evaluation data | Evaluation runs use one frozen config_hash chosen from pilots for the primary configuration; the declared ablation and matched passive-off configurations are frozen with it, each with its own recorded hash (this clause approved, EV-77); baselines get the same tuning budget | AC-27, EV entry for freeze | §06 |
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
| NFR-12 | Liveness means process alive | /healthz fails only when the process cannot serve; never because CPU is high. /readyz alone controls active readiness; configured passive health may additionally exclude an actively ready backend and never overrides readiness (approved in principle, EV-64; the fail-open and probation rules of ADR-11 §4 approved, EV-77) | AC-05, AC-43 | §03, ADR-11 |
| NFR-13 | Gentle rejoin | Recovered or new worker needs 2 successful readiness checks; HALB then ramps its traffic over ~30 s (pilot setting), as it does after a successful passive-health probe; the other policies do not ramp (HALB only, new workers included: approved EV-67, EV-70) | AC-25 | §04, §05 |
| NFR-14 | Correct active-work accounting | Reserved just before ReverseProxy.ServeHTTP, released in a deferred call after it returns, on success, error and cancel paths | AC-11 | §03 |
| NFR-15 | Stale-metric safety | CPU data older than 6 s → Least Requests for that decision, counted; runs with fallback > 5% of decisions flagged | AC-23 | §04 |
| NFR-27 | Independent health dimensions | Readiness and passive health are separate states that never write each other; effective eligibility is derived; fail-open applies only to passive ejection and never overrides readiness; only the designated recovery request resolves a probation (approved EV-67); with the configuration absent, selection is unchanged (remaining rules approved, EV-77) | AC-43, AC-44, AC-45 | ADR-11 |
| NFR-29 | Bounded backend wait | Every forwarded request has a configurable overall forwarding deadline, initially 15 s as a provisional default (approved EV-67); the other timeouts are unchanged and may end a request earlier; it bounds waiting on the backend, not the handler's lifetime, and a stalled client upload holds the handler until the server read timeout (approved EV-70; rules approved EV-77) | AC-51 | ADR-11 §13 |
| NFR-28 | Passive-health evidence | Every ejection, blocked ejection, probe, recovery, fail-open change and readiness change is recorded with time, backend and cause, with the fault injected and cleared times, in a per-run event file that every run has, also with passive health off or with no event (fail-open events and fault times approved EV-64, E05 recording EV-67; format and coverage approved EV-77) | AC-46, AC-50 | ADR-11, §07 |

## Security
| ID | Requirement | Target | Checked by | Source |
|---|---|---|---|---|
| NFR-16 | Network exposure is minimal | NSGs admit worker port, metrics and SSH only from `client_ip_cidr` and the AzureLoadBalancer probe tag (Phase 3: App Gateway subnet / AzureFrontDoor.Backend) | AC-34 (plan review) | §03 |
| NFR-17 | No secrets in git | Credentials, `.env`, `*.tfvars`, Terraform state never committed; SSH keys only; Reader-only service principal for discovery | `.gitignore` (AC-02), AC-34, AC-36 | §03 |
| NFR-18 | No public control surface | No public fault-injection or workload-control endpoint; fault flags are reachable only locally (including the workload fault flag, approved EV-64) | AC-05, AC-46 | §03 |
| NFR-30 | Lab isolation | A measured run and an interactive use of the lab never overlap for one user on one machine: every project entry point that uses the lab takes one exclusive kernel lock before it checks or changes anything, refuses at once when another holds it, and the lock frees when the holder dies; existing run validity rules are not weakened (owner, EV-203) | AC-57 | Design spec, EV-203 |
| NFR-31 | Local control only | The lab page helper listens on loopback only, rejects other Host and Origin values before any action, runs only named operations on allowlisted services with validated values, and its traffic stops when it exits (owner, EV-203) | AC-58 | Design spec, EV-203 |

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
| NFR-23 | Done rule | Items that change code: tests added or updated; `gofmt -l .` empty, `cargo fmt --check`, `go vet ./...`, `cargo clippy --all-targets -- -D warnings`, `go test ./...`, `cargo test --release`, and `make trace` pass (`OR-06`, `OR-13`). Documents-only items: trace check and review | AC-02 (`make check`) | OR-06, OR-13 |
| NFR-24 | Dependencies | Go standard library + `prometheus/client_golang` and the modules it requires; Rust tooling in `rust/` with pinned crates in `rust/Cargo.toml` / `rust/Cargo.lock` (no Python, `OR-13`); others need owner approval | AC-02 (direct module list + `rust/Cargo.toml`) | OR-02, OR-13 |
| NFR-25 | Builds | Static binaries: linux/arm64 (local), linux/amd64 (Azure); multi-arch images via buildx | AC-06, AC-35 | ADR-08 |
| NFR-26 | Identical binaries | Same proxy and worker binary in every config; X-Azure-FDID check compiled in, enforcing only in config D | AC-35 | §03, §06 |
