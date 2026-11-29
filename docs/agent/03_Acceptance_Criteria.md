# 03 Acceptance Criteria

Definition of done for backlog items. **Verify** says exactly how to prove it. Test names are
the names to create; an AC is not met until that test exists and passes. "Evidence" means an EV
entry with the command and its output summary. Numbers come from `02_NFR.md` or the blueprint;
do not change them here. Inside a table cell, `\|` stands for a plain `|` in the command.

## P1.1: foundations and proxy core
| ID | Given / When / Then | Verify | NFR |
|---|---|---|---|
| AC-01 | Given a fresh setup, when the toolchain is checked, then Go, Docker, Docker Compose, git versions and Docker Desktop CPU/memory are recorded | Evidence: output of `go version`, `docker version`, `docker compose version`, `git --version`, `docker info --format '{{.NCPU}} {{.MemTotal}}'` | NFR-06 |
| AC-02 | Given the repo skeleton, when `make check` runs, then gofmt, vet, tests and the trace check pass; `.gitignore` excludes `.env*`, `*.tfstate*`, `*.tfvars`, `.terraform/`; `go.mod` directly requires only approved modules, plus the modules they require (OR-02) | `make check`; `git check-ignore -v` on sample paths; `go list -m -f '{{if not .Indirect}}{{.Path}}{{end}}' all` | NFR-17, NFR-23, NFR-24 |
| AC-03 | Given Go's net/http/httputil source, when ServeHTTP's return point is examined, then it is confirmed whether ServeHTTP returns only after the response body is copied | Evidence: file and line in the Go source for the installed version, plus a test that observes it | NFR-14 |
| AC-04 | Given a running worker, when GET /light, /cpu or /io is called, then it returns 200 with a fixed payload size and an X-Request-ID; /cpu and /io work is bounded and deterministic | `go test ./cmd/worker/... -run 'TestWorkloadEndpoints\|TestWorkloadIgnoresRequestControls\|TestIOCancellation\|TestIOCompletesAtConfiguredDelay'` | NFR-03 |
| AC-05 | Given a running worker, then /healthz is 200 while the process serves, even under CPU load; /readyz fails when the fault flag is set; /metrics exposes request counters, durations and CPU; the fault flag is not reachable from a non-loopback address | `go test ./cmd/worker/... -run 'TestHealthz\|TestReadyz\|TestFaultFlagLocalOnly\|TestMetrics'` | NFR-12, NFR-18 |
| AC-06 | Given the Compose file, when `docker compose up` runs on the M1, then 3 worker containers start and each /healthz returns 200; the image builds for linux/arm64 and linux/amd64 | `docker compose -f deploy/compose.yaml up -d --build`; `docker compose -f deploy/compose.yaml ps`; `curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:18081/healthz` (also 18082, 18083); `docker buildx build --platform linux/amd64,linux/arm64 -f deploy/worker.Dockerfile .` | NFR-25 |
| AC-07 | Given backends from the JSON config, then the registry is safe under concurrent reads and updates, and every policy is called through `Pick(requestClass, eligibleBackends)` | `go test -race ./internal/router/... -run 'TestRegistryConcurrent\|TestPolicyInterface'` | NFR-11 |
| AC-08 | Given a backend, when /readyz fails twice in a row (2 s interval, 1 s timeout), then it becomes unhealthy; after 2 successes it moves to recovering, then healthy; empty pool and stale data give deterministic outcomes | `go test ./internal/health/... -run 'TestStateTransitions\|TestProbeScheduleAndTimeoutDetection\|TestEmptyPoolWaitsForCancellation\|TestCancelDiscardsInFlightProbe\|TestAdversarialDetectionAcrossProbePeriod'` (fake clock) | NFR-09 |
| AC-09 | Given the lab under light load, when one worker is stopped, then the proxy sends it no new requests within 5 s | Integration test `make test-integration` (`TestStoppedWorkerExcluded`); verdict rules (at least 19 requests sent in every second from the stop to 10 s): `go test . -run TestLightVerdict`; evidence with measured seconds | NFR-09 |
| AC-10 | Given the proxy, then Round Robin cycles over eligible backends only; with no eligible backend it returns 503 to a request that reaches backend selection (unmapped route 404, oversize 413 and a chunked body that cannot be read 400 are decided first); it never retries; server and transport timeouts and a request-size limit are set from config; each backend's transport takes its idle-connection limit per host from config | `go test ./internal/router/... -run 'TestRoundRobin\|TestEmptyPool503\|TestNoRetry\|TestLimits'` | NFR-11 |
| AC-11 | Given requests that succeed, fail upstream, or are cancelled by the client, then each backend's active-work count returns to its starting value | `go test -race ./internal/router/... -run TestActiveWorkRelease` | NFR-14 |
| AC-12 | Given P1.1 is finished, then actual hours per PB are recorded and the remaining P1 estimates are reviewed, with the changes or the decision to keep them recorded | Evidence: table of estimate vs actual; backlog updated | — |

## P1.2: baselines, k6, run records
| ID | Given / When / Then | Verify | NFR |
|---|---|---|---|
| AC-13 | Given the lab, when a k6 constant-arrival-rate script runs, then the summary (incl. dropped iterations) is exported as JSON to `results/raw/` | Run the script; file exists; evidence | NFR-01 |
| AC-14 | Smooth weighted RR matches configured weights over a full cycle; Least Requests picks the fewest in-flight, rotating ties | `go test ./internal/router/... -run 'TestSmoothWRR\|TestLeastRequests'` | NFR-05 |
| AC-15 | Least Response Time picks the lowest EWMA latency (new = 0.2·sample + 0.8·old), ties broken by active requests; P2C samples two distinct eligible backends (seeded RNG) and picks fewer in-flight | `go test ./internal/router/... -run 'TestLRT\|TestP2C'` | NFR-05 |
| AC-16 | Given a pilot run, then Docker Desktop resources and each container's `--cpuset-cpus` are recorded, and the run uses the warm-up and size of NFR-02 | Run record + evidence | NFR-02, NFR-06 |
| AC-17 | Given any run, then one CSV row is written with every field in blueprint §07 (run_id … config_hash), and raw k6 output and event log are kept | `go test ./... -run TestRunRecordFields` or analysis-side check; sample row in evidence | NFR-03 |
| AC-18 | The same config gives the same config_hash and any change gives a different one; a run with generator CPU > 80% or dropped > 1% is marked run_valid = false with invalid_reason | `go test ./... -run 'TestConfigHash\|TestRunValidity'` | NFR-01, NFR-04 |
| AC-42 | Given the pinned lab and one seeded load, when one worker is made weak by `--cpus 0.5`, by a 10 ms CFS period with 5 ms quota, and by doubled `cpu_rounds`, then each method has a run record with P50/P95/P99, the weak worker's sustainable rate relative to an unweakened one, GOMAXPROCS and throttling counts; the owner picks one before PB-24 | Run records + EV entry with a per-method table; ADR-10 status accepted | NFR-01, NFR-02, NFR-03, NFR-04, NFR-06 |

## P1.3: HALB and observability
| ID | Given / When / Then | Verify | NFR |
|---|---|---|---|
| AC-19 | Given `make lab`, then Prometheus shows proxy and all workers as targets `up`, and Grafana has panels for request rate, latency, errors, routing decisions, fallback rate, backend state and event markers; the proxy records each request's backend and assignment time, linked as evidence for AC-09 | Screenshot or exported dashboard JSON + evidence; a log or export showing per-request backend and assignment time | NFR-03, NFR-09 |
| AC-20 | Worker CPU is sampled every 2 s; the proxy knows each sample's age in seconds | `go test ./... -run 'TestCPUSampling\|TestMetricAge'` | NFR-15 |
| AC-21 | HALB computes S = wC·C + wL·L + wA·A + wE·E with every term in [0,1), f(x) = x/(1+x), weights per class from §04 summing to 1, samples two distinct eligible workers and picks the lower score | `go test ./internal/router/... -run TestHALBScore` (table tests) | NFR-05 |
| AC-22 | With no latency samples for 10 s, a worker's class EWMA moves halfway toward the class reference every 10 s | `go test ./internal/router/... -run TestHALBIdleDecay` (fake clock) | NFR-15 |
| AC-23 | When a worker's CPU data is older than 6 s, that decision uses Least Requests and the fallback counter increments; runs with fallback > 5% are flagged | `go test ./internal/router/... -run TestHALBStaleFallback` | NFR-15 |
| AC-24 | Degraded mode turns on after pool error EWMA > 5% for 2 consecutive 5 s intervals, off after 3 consecutive intervals < 2%; while on, score × (1 + 2·E) | `go test ./internal/router/... -run TestHALBDegradedMode` | NFR-10 |
| AC-25 | A recovered or new worker joins only after 2 successful readiness checks and its traffic share ramps over the configured slow-start window | `go test ./... -run TestSlowStart` | NFR-13 |
| AC-26 | A fixed-seed benchmark runs once per policy (all six) and produces valid run records | Run records in `results/`; evidence | NFR-03, NFR-05 |

## P1.4–P1.5: evaluation and v0.1
| ID | Given / When / Then | Verify | NFR |
|---|---|---|---|
| AC-43 | Given the evaluation configuration is not yet frozen, then the owner has recorded a decision on shared backend failure handling and on any latency-policy variant; `lrt` keeps its AC-15 definition and any enhanced policy has its own name; failure observations are kept apart from successful-latency samples; no request is retried; every new parameter is set from pilot runs held apart from evaluation data and is part of the `config_hash` | Evidence: EV entries with the decision, pilot run IDs and chosen values; tests named in the approved design | NFR-04, NFR-05, NFR-11 |
| AC-27 | Pilot runs set RR sustainable capacity, cost units, calibrated concurrent capacity and class reference latencies; settings frozen with one config_hash | Evidence: values, pilot run IDs, frozen config_hash | NFR-04 |
| AC-28 | Each experiment run (E01–E04, E06, E07, ablations) has a run record; invalid runs are kept and labelled; policy order randomized | Run records + evidence listing run IDs | NFR-01, NFR-05 |
| AC-29 | H1: ≥ 5 paired runs (more if pilot spread > 10%) of E05 on the frozen config; median paired P95 difference HALB vs Least Requests and success-rate difference reported, whatever the outcome | Analysis notebook output + evidence | NFR-04 |
| AC-30 | Local failure drill at load below two-worker capacity: ≥ 99% success over the window; detection time and transient loss reported separately | Run record + evidence | NFR-10 |
| AC-31 | The notebook reproduces every reported number from `results/` (paired differences, median, range, n) | Run notebook from clean state; evidence | NFR-03 |
| AC-32 | On a clean clone, `make lab` plus the README quick start brings up the lab and one request succeeds through the proxy | Fresh-clone test; evidence | NFR-25 |
| AC-33 | v0.1.0 tag exists with README, diagrams, dataset and write-up; no Azure resources exist | `git tag`; `az group list` shows no project groups; evidence | NFR-21 |

## Phase 2 (outline: refine before starting)
| ID | Given / When / Then | Verify | NFR |
|---|---|---|---|
| AC-34 | `terraform validate` and `plan` pass; plan shows East Asia, ≤ 3 B2ats_v2, no overprovisioning, NSG sources limited per NFR-16; no state or tfvars tracked | `terraform plan` output reviewed by owner; `git ls-files` | NFR-16, NFR-17, NFR-20 |
| AC-35 | A new VMSS instance serves /healthz with no manual step (cloud-init → Storage → systemd), running the same amd64 binary as other configs | Evidence: instance boot log + curl | NFR-25, NFR-26 |
| AC-36 | Discovery lists VMSS instance public IPs with a Reader-only principal, refreshes every 10–15 s and keeps the last good snapshot on API error | `go test ./internal/discovery/... -run 'TestRefresh\|TestKeepLastGood'` (fake API) | NFR-17 |
| AC-37 | Budget alerts at 50/75/90% exist and resources carry project tags | Evidence: `az consumption budget list` or portal screenshot | NFR-19 |
| AC-38 | After each session, all roots used are destroyed in order and no residual disks, IPs, NICs or NAT gateways remain | Evidence: `az resource list` outputs | NFR-22 |
| AC-39 | ≥ 3 E08 repair drills with 2 workers, each recording fault UTC time, grace period, repair action, serviceState and activity-log evidence | Evidence per drill | NFR-10, NFR-20 |
| AC-40 | Azure E01/E06/E07 for configs A and B in one session: RTT measured, credit metric logged, ranking/direction compared with local | Run records + evidence | NFR-07, NFR-08 |
| AC-41 | v0.2.0 tagged with Azure dataset, analysis and teardown evidence | `git tag`; evidence | NFR-22 |
