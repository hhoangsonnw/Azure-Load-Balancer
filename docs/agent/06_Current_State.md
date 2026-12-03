# 06 Current State

Update at the end of every session. This is the first place an agent looks to know where the work stands.

**Last updated:** 2026-12-03 (PB-20 merged, EV-124, EV-125; PB-55 added and merged, EV-126, EV-127; PB-21 done and merged, EV-129, EV-130)
**Phase:** P0 done (EV-01, EV-02). Phase 1 in progress; the P1.1 exit criterion is met (EV-41). Gate 1 in force: no Azure spend (NFR-21).
**Next ready item:** PB-22 (HALB degraded mode and slow start); PB-55 (reject repeated config keys, ready, EV-126); PB-49 needs OQ-51, OQ-14 and OQ-77 answered first; PB-54 waits for OQ-47 load values. The owner picks. Branch each from `main`. Push or merge only on the owner's word.

## What exists
- Blueprint v3 (`docs/blueprint/`), this agent pack, `CLAUDE.md`, `.claude/settings.json`, `scripts/check_trace.py`.
- Multi-agent harness (EV-16): `cloudadapt-orchestrator` skill, `pb-reviewer` agent, `AGENTS.md`,
  5 project skills (`skills-lock.json`), trail code graph (`trail build`; `.trail/` kept out of git via `.git/info/exclude`, just-me mode, EV-23).
- Toolchain recorded (EV-18): Go 1.27.4, Docker 29.1.3 (8 CPUs / 8 GiB), Compose v2.40.3, git 2.54.0, k6 2.4.0.
- Repo skeleton (EV-21): `go.mod` (module `github.com/hhoangsonnw/Azure-Load-Balancer`, go 1.27.4), `Makefile` (`check`, `fmt`, `vet`, `test`, `test-integration`, `trace`, `lab` stub), `.gitignore`, MIT `LICENSE`, README, blueprint §03 dirs with `.gitkeep`, `repo_test.go` (TestGitignoreSecrets).
- `internal/router/reverseproxy_test.go`: TestServeHTTPReturnsAfterBody (AC-03, EV-22): ServeHTTP returns after the body copy; release active work in a `defer` (PB-10).
- Worker workload API (EV-25): `cmd/worker` serves GET /light, /cpu, /io (sizes and work from `config/worker.json`, EV-24), X-Request-ID echo/generate, `-config` and `-listen` flags (listen required).
- Worker health and metrics (EV-27): GET /healthz (always 200), /readyz (503 while the fault flag is set), /metrics (client_golang v1.25.0, per-mux registry: `worker_http_requests_total`, `worker_http_request_duration_seconds`, process and Go collectors). Routes on an `http.ServeMux` behind a wrapper: GET only; 404/405 have empty bodies. Fault flag: SIGUSR1 sets, SIGUSR2 clears, no HTTP surface (EV-26); `docker kill -s USR1 <container>` in the lab. It fails only /readyz; the Azure repair drill needs a /healthz failure (stop the process).
- Worker image and lab (EV-29): `deploy/worker.Dockerfile` (multi-stage, cross-compiled static binary, `FROM scratch`, non-root, linux/amd64 + linux/arm64 via buildx), `.dockerignore`, `deploy/compose.yaml` (project `cloudadapt`, worker1–3 on 127.0.0.1:18081–18083 -> :8080; no healthcheck, no CPU limits yet). Ports fixed by EV-28: proxy 18080, Prometheus 19090, Grafana 13000. Containers are `cloudadapt-workerN-1`.
- Proxy core types (EV-30), package `internal/router`: `LoadConfig` (JSON backends + routes), `Class` light/cpu/io, `Routes.Classify`, `Registry` (synchronized, backends start not eligible; `SetEligible`, `Eligible`), `Policy` interface `Pick(Class, []*Backend) (*Backend, error)`, and `Choose`, the only place a policy is called (returns `ErrUnmappedRoute` / `ErrNoEligible`). (State as of PB-07; the proxy itself is below.)
- Health checker (EV-35), package `internal/health`: `NewChecker(backends, registry, transport)`, `Run(ctx)`, `Status(name) (state, since, ok)`; states unhealthy / recovering (eligible, 30 s) / healthy; probe 2 s, timeout 1 s, 2 failures or successes (constants). Default transport: no proxy, no keep-alives. `cmd/proxy` runs it. PB-09 transports must set `Proxy = nil`; PB-22 reads state and since from one `Status` call.
- Proxy (EV-37): `go run ./cmd/proxy -config config/proxy.json` (on the host, 127.0.0.1:18080; lab workers via Compose); backends eligible about 2 s after start. `RoundRobin`, `NewProxy` (one transport per backend, no retries, 404/503/502/413), `NewServer`. PB-10 added active-work accounting at that single call (below). Open notes: client-caused errors are logged as backend 502 (PB-18/PB-20); keep `idle_conn_timeout_ms` below worker idle timeouts;
- Active-work accounting (EV-39): `Registry.Reserve(name)` returns the release func, `Registry.Active(name)` reads the in-flight request count; the proxy reserves right before `ServeHTTP` and releases in a `defer`. No cost units yet (PB-20, EV-38). PB-14: `Choose` and `Reserve` are separate steps, so concurrent picks can see the same counts.
- Lab proxy and integration test (EV-40, EV-41): Compose service `proxy` (`deploy/proxy.Dockerfile`, `config/proxy.compose.json`, published 127.0.0.1:18080); stop it before running the proxy on the host. The two proxy configs may differ only in listen and backend URLs (`TestComposeConfigParity`). `make test-integration` (needs Docker, not part of `make check`) sends 20 requests/s, stops worker2 and requires exclusion within 5 s. After a fresh start backends take about 4 s to become eligible.
- AC-09 is judged from client outcomes; per-request backend assignment is recorded in PB-18 (EV-44).
- Baseline policies (EV-52, EV-53): `-policy rr` (default), `wrr` (`SmoothWRR`, optional backend `weight`, omitted 1; a fresh cycle whenever the eligible set changes), `lr` (`NewLeastRequests(registry)`, fewest in-flight, rotating ties). Compose: `POLICY=lr docker compose ... up`. The forwarding deadline came later (OQ-23; PB-53, below).
- Forwarding deadline (EV-99): `transport.forward_deadline_ms` (15000 when omitted, set in both lab configs, part of `config_hash`), one context deadline per forwarded request; loading requires response-header timeout < deadline and read timeout + deadline < write timeout. No retries.
- `lrt` and `p2c` (EV-54, EV-58): `-policy lrt` (EWMA of successful full replies per backend and class, factor `lrt_ewma_alpha`, default 0.2) and `p2c` (`-seed`, default 1); the proxy feeds samples through the optional `LatencyObserver`.
- Passive health core (PB-48, EV-108): optional `passive_health` block (`consecutive_failures`, `cooldown_ms`, `max_ejected`, all required, no defaults); `internal/router/passive.go` (state machine, cap, one recovery probe, fail-open) and `outcome.go` (one classification per forwarded request). `NewProxy` options `WithOutcomeConsumer` (PB-20 error term) and `WithPassiveEvents` (callbacks must not panic; run outside the lock, so unordered). **Neither lab config has the block, so the lab behaves as before.** PB-49 still needs the event lines, generation, failure-run length and cooldown end in events. Limitations: a Content-Length upload that cannot finish is ambiguous also when the backend half-closed or replied garbled (OQ-78); a complete reply crossing the deadline is neutral (OQ-75).
- **Known `lrt` limitations (EV-56, PB-48 to PB-52):** a backend that only fails stays "fastest" (F-A) and a fast backend that starts failing keeps its average (F-B) whenever passive health is off, as in the lab now; with the block on, ejection removes such a backend in tests (L-1 and the cap still apply). A slower-measured backend is never remeasured (F-C, PB-51). Do not use `lrt` results as a final baseline until resolved. Design (approved, EV-77): `docs/adr/ADR-11-passive-health.md`; pilot: `docs/research/2026-11-29-pb50-pilot-plan.md`.
- k6 (EV-51): `experiments/k6/light.js`, run with `-e RATE= -e DURATION= -e VUS=` and `--summary-export=results/raw/<name>.json` against the lab proxy; two learning runs are in `results/raw/`.
- Pilot procedure and run record (EV-80, EV-88): `experiments/README.md`; `RATE=200 DURATION=60s VUS=50 experiments/pilot.sh <name>` (needs Docker, Go, git; optional `SCENARIO`) recreates the lab, runs `experiments/k6/pilot.js` in the pinned Compose `k6` service and writes `results/raw/<name>/` (env.json, summary.json, k6.log, k6_cpu.log, services.log, checks.json) plus one row in `results/runs.csv` (25 fields of blueprint §07). `internal/runrecord` and `cmd/runrecord` hold the validity rules, `config_hash` (proxy and worker config files) and `git_commit` (`-dirty` makes a run invalid); `experiments/analysis/runs.py` reads the table. `run_valid` and `invalid_reason` decide; a run name is used once. CPU pins: k6 0-1, proxy 2, workers 3/4/5, 6-7 unused. Earlier PB-16 results are the flat `results/raw/pb16-*.json` files.
- Run record limits, open (EV-88): `cpu_sd` is `unavailable`; sampler coverage has no limit (OQ-68); closing the terminal during k6 loses the k6 summary; commit and config hash are read before the build; SIGKILL leaves no row; a worker excluded by health checks while still running is not detected (EV-80).
- Weak-worker pilot (EV-92 to EV-95): `experiments/pilot.sh` options `TARGET`, `WEAK` (none, a, b, c) and `MIX` (light, e04), overlays `deploy/weak-{a,b,c}.yaml`, `workers.json` per run (`experiments/README.md`). E05 uses option A, `--cpus 0.5` (ADR-10). Runs `pb47-climb-*` and `pb47-lat-*` are pilot data only (NFR-04); sustainable rate 1400 requests/s unweakened, 700 for A.
- Monitoring (PB-18, EV-112): the proxy serves `GET /metrics` on its own listener (`internal/metrics`: `proxy_requests_total{backend,class,code}` with code `aborted` for cut replies, `proxy_request_duration_seconds`, `proxy_routing_decisions_total`, `proxy_backend_state` 0/1/2); no route may use `/metrics`. `-assignment-log` (Compose `ASSIGNMENT_LOG`, off by default) writes one JSON line per assignment. `make lab` starts the lab plus Prometheus (19090, 2 s scrape) and Grafana (13000, anonymous viewer; the image's default admin password is unchanged, port bound to 127.0.0.1) on CPUs 6,7; needs 8 Docker CPUs. Dashboard `observability/dashboards/cloudadapt.json`; evidence in `observability/evidence/`. Limits: "Fallback rate" has data only under `-policy halb` (needs a `halb` config block, PB-21); passive health state and injected fault times are not shown (PB-49); a pilot run does not stop monitoring (OQ-85).
- Worker CPU sampling (PB-19, EV-118): `health.NewCPUSampler`, started by `cmd/proxy` under every policy, reads each backend's `/metrics` every 2 s (1 s limit); `Registry.CPU(name)` returns the use of the worker's CPU limit and the sample's age, `ok` false before the first sample. No sample on the first read, after a restart or after a gap over 6 s. PB-20 must cap the ratio (it can exceed 1) and PB-21 treats old or missing data. Limits: a nested cgroup CPU limit (for example systemd `CPUQuota` on a VM) is not seen; nothing exports the sample or its age; the cost of the reads is unmeasured.
- HALB scoring (PB-20, EV-124): `-policy halb` with `router.HALB` (two distinct workers, lower score wins; C, L, A, E terms with the §04 class weights; error term from the shared outcome classification, ADR-11 §9). Needs a `halb` block in the proxy config (`reference_latency_ms` per class and `capacity_units`, no default; `cost_units` default 1/4/2; `error_awareness` default true). **Neither lab config has the block, so `-policy halb` stops at startup in the lab until values are set** (PB-23 or PB-24). Idle decay and the stale-CPU fallback (PB-21, EV-129): the latency average of each backend and class moves halfway toward the class reference after every full 10 s without a sample (a step function); a choice where either of the two drawn workers has no CPU reading or one older than 6 s uses the existing Least Requests over all eligible workers and counts it in `proxy_halb_fallback_total`, exported for `-policy halb` only; the 5% run flag and the `fallback_rate` run-record field are PB-23's (OQ-95). Not built yet: degraded mode and slow start (PB-22). Repeated JSON keys are accepted by `LoadConfig` and `ConfigHash` alike, with a blind spot in the hash (EV-122); PB-55 (AC-56, EV-126) closes it. The README policy table does not list `halb` yet.
- The P0 test VM was deleted; whether any resource remains in Azure is unchecked (OQ-04).

## What does not exist yet (do not assume it does)
- HALB degraded mode and slow start; HALB values for the lab configs; the fallback flag in run records; passive-health pilot values and per-run event files; any evaluation results (existing runs are learning, verification or pilot data).

## Last session
- Earlier sessions: see `07_Evidence_Log.md`.
- 2026-12-01: PB-47 measurement runs done on the owner's `start runs` (EV-93); the owner picked option A and ADR-10 was accepted (EV-94); OQ-73 raised. PB-47 done (AC-42, EV-95): one review FIX (stale state text), then PASS.
- 2026-12-01: owner ordered the merge of PB-47 into `main`, the cleanup of its worktrees and branches, and the push of `main` (EV-96).
- 2026-12-01: PB-53 started; execute, QA, two review FIX rounds and the fallback round; QA failed the fallback's rewritten tests as weaker proofs; blocked (EV-97, OQ-74).
- 2026-12-01: owner chose to restore the earlier tests with two changed values (EV-98); QA and review PASS; PB-53 done (AC-51, EV-99).
- 2026-12-01: owner ordered the merge of PB-53 into `main`, the cleanup of its worktree and branches, and the push of `main` (EV-100).
- 2026-12-01: README rewritten and repository cleanup applied on the owner's request (EV-101).
- 2026-12-01: owner ordered the merge of the cleanup into `main` and the push; items 5 to 7 are kept, the owner's uncommitted files stay local (EV-102).
- 2026-12-01: PB-48 (risky tier, EV-103): execute, QA, adversarial, review FIX, fix round, QA, review PASS; the owner decided OQ-75, OQ-76 and OQ-78 (EV-104 to EV-108). Done (EV-108).
- 2026-12-01: owner ordered the merge of PB-48 into `main`, the cleanup of its worktree and branches, and the push of `main` (EV-109).
- 2026-12-01: PB-18 built by the agent on the owner's choice (EV-110, EV-111) and done (AC-19, EV-112); awaiting the owner's merge.
- 2026-12-01: README rewritten with test guides and screenshots on the owner's request, on branch `docs-readme-rewrite` (from `pb-18-monitoring`, not merged or pushed, EV-113).
- 2026-12-01: owner ordered the README fix and the merge of PB-18 and the README into `main`; pushed with branch cleanup as offered (EV-114).
- 2026-12-01: README Mermaid chart replaced by an architecture picture checked against the running lab, on branch `docs-architecture-diagram` (EV-115); the owner ordered its merge into `main` and the push (EV-116). The owner wants the diagram-design tool used for every diagram.
- 2026-12-02: PB-19 started (EV-117, the owner picked the mechanism); execute, QA, review FIX, fix, QA, review PASS; done (AC-20, EV-118).
- 2026-12-02: owner ordered the merge of PB-19 into `main`, the cleanup of its worktree and branches, and the push of `main` (EV-119).
- 2026-12-02: owner approved the HALB error-term rules (OQ-46, EV-120); PB-20 not started.
- 2026-12-02: PB-20 started (EV-121); execute, QA, adversarial, review BLOCK (EV-122); the owner decided OQ-92 (EV-123). Proposed for the owner's approval, not in the backlog: reject repeated JSON keys in the config loader and in `ConfigHash`.
- 2026-12-02: PB-20 done (AC-21, AC-54, EV-124) after fix rounds, one more review FIX and PASS.
- 2026-12-02: owner ordered the merge of PB-20 into `main`, the cleanup of its worktree and branches, and the push of `main` (EV-125).
- 2026-12-02: owner approved the proposed item; PB-55 and AC-56 added on branch `pb-55-config-repeated-keys` (EV-126), then merged into `main` and pushed on the owner's "merge" (EV-127).
- 2026-12-02 and 2026-12-03: PB-21 started (EV-128, the owner decided OQ-93 to OQ-95); execute, QA, adversarial (9 of 9 held), review PASS; done (AC-22, AC-23, EV-129).
- 2026-12-03: owner ordered the merge of PB-21 into `main`, the cleanup of its worktree and branches, and the push of `main` (EV-130).

## Open questions
Agents: do not guess the answer. Use the default only if one is stated; otherwise ask.
Answered rows keep a short topic; the full question is in git history and the cited evidence entry.

| ID | Question | Needed by | Default if unanswered | Status |
|---|---|---|---|---|
| OQ-01 | Go module path / repo name | PB-02 | — | answered: `github.com/hhoangsonnw/Azure-Load-Balancer` (EV-19) |
| OQ-02 | Local ports | PB-06 | — | answered: host 127.0.0.1 proxy 18080, workers 18081–18083 (container :8080), Prometheus 19090, Grafana 13000 (EV-28) |
| OQ-03 | How the proxy gets each worker's CPU sample and its age | PB-19 | Agent proposes options in PB-19; owner picks | answered: the proxy reads each worker's `/metrics` every 2 s; the worker adds its uptime and CPU limit (EV-117) |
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
| OQ-14 | Upper bounds for worker config values (bytes, cpu_rounds, io_wait_ms, and the fault delay and error count) so a bad config fails at startup | PB-49 | None; ask (EV-25) | open |
| OQ-15 | Reply for an unmapped route | PB-09 | — | answered: the proxy returns 404 with an empty body and contacts no worker (EV-34) |
| OQ-16 | Initial backend eligibility | PB-08 | — | answered: not eligible until 2 consecutive successful readiness probes (EV-34) |
| OQ-17 | Idle connections per backend | PB-09 | — | answered: 100 idle connections per backend (EV-36) |
| OQ-18 | Keep the §04 weighted-sum HALB, or switch to a two-step rule (hot/cold on cost-weighted active work, then latency) with CPU as an RQ2 ablation? Decide before any evaluation run | PB-20 | Keep the §04 weighted sum (EV-33) | answered: the default, the §04 weighted sum (EV-121) |
| OQ-19 | Proxy server and transport timeouts | PB-09 | — | answered: read header 5 s, read 10 s, write 30 s, idle 60 s; dial 1 s, response header 10 s, idle connection 30 s (EV-36) |
| OQ-20 | Largest request body | PB-09 | — | answered: 1 MiB, then 413 (EV-36) |
| OQ-21 | What active-work accounting stores | PB-10 | — | answered: in-flight request count only; PB-20 adds cost units (EV-38) |
| OQ-22 | An early upstream reply (e.g. 413) stays buffered while a known-length upload is incomplete, until the upload ends or the server read timeout (10 s) passes (Go `ReverseProxy` body close; PB-09 path, no AC covers it). Fix, or accept? | PB-24 | None; ask (EV-39) | open |
| OQ-23 | End-to-end deadline for a stalled upstream | PB-14 | — | answered: revisited; 15 s overall forwarding deadline, initial provisional default, PB-53 (EV-64, EV-67) |
| OQ-24 | Where the lab proxy runs | PB-11 | — | answered: Compose service, container port 8080, published 127.0.0.1:18080, own config with service names (EV-40) |
| OQ-25 | AC-09 light load and test length | PB-11 | — | answered: 20 requests/s to /light (one every 50 ms) until 10 s after the stop (EV-40) |
| OQ-26 | Revising Phase 1 estimates | PB-12 | — | answered: time is reference only, output and progress matter; agent's reading: no estimate changed (EV-42) |
| OQ-27 | Recording the owner's hours | PB-12 | — | answered: no (EV-42) |
| OQ-28 | Audit wording fixes (F-02, F-09 to F-12) | Audit fixes | — | answered: approve all wording fixes (EV-44) |
| OQ-29 | Audit rule clarifications (F-03, F-06, F-07, F-17, F-18) | PB-13 | — | answered: all four approved (EV-44) |
| OQ-30 | AC-09 test and backend-assignment recording (F-01, F-08) | Audit fixes | — | answered: tighten the test now; assignment recording in PB-18 (EV-44) |
| OQ-31 | Blueprint drill text and subtitle (F-21, F-29) | Audit fixes | — | answered: fix both (EV-44) |
| OQ-32 | AC-09 load-spread check (N-02) | Audit fixes | — | answered: at least 19 requests in every 1 s slot from the stop to 10 s (EV-48) |
| OQ-33 | Backend-assignment evidence in AC-19 (N-03) | PB-18 | — | answered: added to AC-19 (EV-48) |
| OQ-34 | Commit the settings change (F-17) | Audit fixes | — | answered: commit it (EV-48) |
| OQ-35 | PB-13 learning-run load | PB-13 | — | answered: 20 requests/s, 30 s, 10 VUs; forced-drop run 500 requests/s, 1 VU, 5 s (EV-51) |
| OQ-36 | Smooth weighted RR weights | PB-14 | — | answered: optional `weight` per backend in the proxy config, omitted means 1 (EV-52) |
| OQ-37 | Choosing the policy at run time | PB-14 | — | answered: `-policy` flag, `rr` (default), `wrr`, `lr` (EV-52) |
| OQ-38 | Least Response Time sample | PB-15 | — | answered: full reply, forwarding to copy complete; errors, cancels and 5xx not counted (EV-54) |
| OQ-39 | Latency average per backend or per class | PB-15 | — | answered: one average per backend and request class (EV-54) |
| OQ-40 | Ranking an unsampled backend | PB-15 | — | answered: no sample counts as fastest, fewer active requests among them; no idle decay (EV-54) |
| OQ-41 | EWMA factor and P2C seed | PB-15 | — | answered: optional factor in the proxy config, default 0.2; `-seed` flag, default 1, recorded per run (EV-54) |
| OQ-42 | Failure handling and recovery | PB-20 (HALB interaction), PB-24 (all) | — | answered: shared passive health approved in direction, with refinements (EV-59); revised design approved with OQ-49 (EV-77) |
| OQ-43 | Ejected, not-ready backend and the ejection cap (U-1) | PB-48 | — | answered: counts toward the cap; limitation L-1 accepted (EV-64, EV-67) |
| OQ-44 | Stalled backend without a deadline (U-2) | PB-48 | — | answered: forwarding deadline for all requests, 15 s provisional (EV-67); attribution rules approved (EV-77) |
| OQ-45 | ADR-11 proposed points (U-3) | PB-48 | — | answered in principle (EV-64); exact rules of ADR-11 §4 to §6 approved (EV-77) |
| OQ-46 | Approve the error-term rules of ADR-11 §9: no estimate until a first sample, which sets it, discarded after 10 s idle, term omitted when either candidate lacks one, all success and failure samples counted, one pool EWMA, meaning of off and its field `halb.error_awareness`; this replaces §04's conservative defaults for E | PB-20 | None; ask | answered: approved as written in ADR-11 §9 (EV-120) |
| OQ-47 | Approve the pilot-plan §3 load values (before PB-54) and the §4 to §8 values and rules (before PB-50): duration formula and ranges of `o` and `u` (PF2 variation and the 70 s minimum already approved), faulted worker, exposure rule, `lrt` in PF5, F and R, tests X-1 to X-5, the tie and inconsistency rules, repetitions, and the PB-52 pass rule including plain `lrt` out of PF3 there | PB-54 | None; ask | open; concrete proposals made (EV-67) |
| OQ-48 | Enhanced latency baseline: exploration interval, n, W, share threshold s, P95 tolerance T, evaluation budget, PF4 delay and timing, and the decay parameters if that design is compared | PB-51 | None; ask | open; deferred until PB-51 |
| OQ-49 | Approval of the ADR-11 design | PB-53 | — | answered: approved at d7561e1 (EV-77) |
| OQ-50 | Run length and validity for fault runs | PB-50 | — | answered: fixed duration and rate for PF5 (EV-64), extended to PF1 and PF2 by OQ-55 (EV-67) |
| OQ-51 | Approve the workload-fault signal pair (proposed SIGALRM on, SIGVTALRM off; SIGHUP would change termination behaviour), the error-count burst method and the worker's signal and count log lines | PB-49 | None; ask (EV-63) | open; candidates only (EV-67), pair measured (EV-68) |
| OQ-52 | Slow start after HALF-OPEN to CLOSED (U-5) | PB-48 | — | answered: HALB ramps after a successful probe and after readiness recovery; baselines unchanged (EV-64, EV-67) |
| OQ-53 | Which policies slow-start on readiness | PB-22 | — | answered: HALB only; the five baselines select as ordinary (EV-67) |
| OQ-54 | Passive health in the evaluation configuration | OQ-49 | — | answered: on in the primary configuration with identical settings; events for every E05 run; matched off runs if ejection affects E05 (EV-67) |
| OQ-55 | PF1 and PF2 run length under `lrt` | OQ-49 | — | answered: fixed duration, rate, fault timing and paired seeds for all PF1 and PF2 configurations (EV-67) |
| OQ-56 | Enhanced latency baseline and the `lrt` factor | PB-51 | — | answered: factor 0.2, no dependency on PB-24; an included variant runs the scenarios plain `lrt` runs; PB-52 depends on PB-51 (EV-67) |
| OQ-57 | An included latency variant is evaluated at factor 0.2, while the blueprint sweeps plain `lrt`'s factor on later pilots: in formal runs, do both keep 0.2, or may they differ (reported as a confound)? | PB-24 | None; ask (EV-67) | open |
| OQ-58 | Which policies ramp a new worker | PB-22 | — | answered: only HALB ramps a newly added worker, with the PB-22 mechanism (EV-70) |
| OQ-59 | What `detection_s` measures | PB-24 | — | answered: detection_s is active-readiness exclusion; passive ejection and effective exclusion recorded separately (EV-70); origins and representation approved (EV-77) |
| OQ-60 | Where k6 runs | PB-16 | — | answered: Compose service pinned to its own CPUs; image `grafana/k6:2.4.0` approved (EV-79) |
| OQ-61 | Pilot warm-up length | PB-16 | — | answered: 30 s (EV-79) |
| OQ-62 | PB-16 verification load | PB-16 | — | answered: 200 requests/s, 60 s measured, 50 pre-allocated VUs (EV-79) |
| OQ-63 | Generator CPU rule | PB-17 | — | answered: any sample above 80% of k6's two CPUs (160% in docker stats) in the measured phase invalidates; mean and peak recorded (EV-82) |
| OQ-64 | What `config_hash` covers | PB-17 | — | answered: the proxy and worker config files only (EV-82) |
| OQ-65 | Runs with uncommitted changes | PB-17 | — | answered: `-dirty` suffix and run_valid = false (EV-82) |
| OQ-66 | Where run outputs go | PB-17 | — | answered: folder per run `results/raw/<run_id>/`, one row in `results/runs.csv` (EV-82) |
| OQ-67 | PB-17 blocked: pilot script hang | PB-17 | — | answered: one extra fix round, process-group isolation in the Go tool (EV-85) |
| OQ-68 | A `docker stats` call that hangs until the measured phase ends leaves part of it unsampled and the run still valid (review of PB-17). Add a limit (call time, gap or sample count), and what value? | PB-24 | Keep EV-83: no minimum, the sample count is recorded | open |
| OQ-69 | Late Ctrl-C marking a run invalid | PB-17 | — | answered: accept and document it (EV-87) |
| OQ-70 | PB-47 capacity measurement | PB-47 | — | answered: one worker, E04 mix, steps of 100 requests/s; highest valid step with 10,000 successes and 99% success (EV-91) |
| OQ-71 | PB-47 latency-run load | PB-47 | — | answered: 3 × 50% of the lowest weak-worker sustainable rate, 30 s warm-up, 50 VUs (EV-91) |
| OQ-72 | PB-47 runs per setup | PB-47 | — | answered: 3 runs per setup, rotated order (EV-91) |
| OQ-73 | At 50% of the weak worker's sustainable rate, method A did not throttle and all-class latency matched the unweakened setup (EV-93). What offered load does E05 use relative to the weak worker's capacity, and is latency also recorded per request class? | PB-24 | None; ask (EV-93) | open |
| OQ-74 | PB-53 blocked: rewritten tests rejected | PB-53 | — | answered: restore the earlier tests, change only the two timing values, then QA and review (EV-98) |
| OQ-75 | A 2xx or 3xx reply that is copied whole but crosses the forwarding deadline is classed client or ambiguous (ADR-11 §13 table, which AC-44 points to), while the §5 success row also matches and `lrt` samples it. Which class? | PB-48 | None; ask (EV-105) | answered: keep neutral, as the §13 table gives it (EV-106) |
| OQ-76 | A backend resets the connection before headers while the proxy is still uploading: ambiguous (AC-44, EV-70: unfinished upload, responsibility not established) or backend failure (ADR-11 §5: reset before headers)? Today the class depends on request framing | PB-48 | None; ask (EV-105) | answered: ambiguous for both framings (EV-106) |
| OQ-77 | A failed recovery probe is reported as `ejected` after `probe_result`; ADR-11 §8 names no reopen event, and this affects the run-length field and first-ejection time of the event file | PB-49 | None; ask (EV-105) | open |
| OQ-78 | During an unfinished Content-Length upload, a backend half-close or malformed reply also ends ambiguous (Go returns the write error), while ADR-11 §5 lists both as backend failure and AC-44 makes an unfinished upload ambiguous | PB-48 | None; ask | answered: keep ambiguous, a known limitation (EV-107) |
| OQ-79 | Prometheus and Grafana image versions for the lab. Latest releases read on 2026-12-01, both with arm64 images: `prom/prometheus:v3.16.0`, `grafana/grafana:13.3.2` | PB-18 | None; ask | answered: those two tags (EV-110) |
| OQ-80 | Where the proxy serves its metrics: `/metrics` on its existing listener (no new port), or a separate listener | PB-18 | None; ask | answered: `/metrics` on the existing listener (EV-110) |
| OQ-81 | AC-19 starts from `make lab`, which is a stub (named for PB-06 and PB-31). Does PB-18 implement it? | PB-18 | None; ask | answered: yes, a small `make lab`; the quick start stays in PB-31 (EV-110) |
| OQ-82 | Prometheus scrape interval for the lab: no file gives a value (the tool default is 1 minute, longer than the 2 s readiness probe) | PB-18 | None; ask | answered: every 2 s (EV-111) |
| OQ-83 | Grafana reads provisioning files only with a `.yaml` or `.yml` name, while OR-09 and `AGENTS.md` allow no YAML but Compose files | PB-18 | None; ask | answered: allow the two Grafana provisioning files, JSON syntax inside, as an exception (EV-111) |
| OQ-84 | When the per-request backend assignment record is on: always, or on in `make lab` and off in pilot and measured runs | PB-18 | None; ask | answered: on in `make lab` and the failover check, off in pilot and measured runs unless asked (EV-111) |
| OQ-85 | Do measured runs keep Prometheus and Grafana running? Today a pilot run does not stop them, and the run record does not say whether they ran | PB-24 | None; ask (EV-112) | open |
| OQ-86 | Time limit for one worker CPU sample read | PB-19 | — | answered: 1 s (EV-117) |
| OQ-87 | Under which routing policies the proxy samples worker CPU | PB-19 | — | answered: all (EV-117) |
| OQ-88 | HALB class reference latencies and concurrent capacity before PB-24 calibrates them | PB-20 | — | answered: required config fields with no default; the lab configs get none (EV-121) |
| OQ-89 | One concurrent capacity for all workers, or one per worker | PB-20 | — | answered: one for all (EV-121) |
| OQ-90 | Latency term of a worker with no latency sample for the class | PB-20 | — | answered: the class reference, so the term is 0.5 (EV-121) |
| OQ-91 | CPU term of a worker with no CPU reading, until PB-21 adds the fallback | PB-20 | — | answered: CPU is left out of that choice for both candidates; a reading of any age is used (EV-121); replaced by OQ-93 when PB-21 lands (EV-128) |
| OQ-92 | Duplicate JSON keys: `LoadConfig` accepts them for every field, with the last value or a merge, and `runrecord.ConfigHash` keeps the last, so one hash can stand for two effective configs. PB-20's attack tests reject them inside the `halb` block (EV-122). Reject them in the `halb` block only, accept and record the limitation, or also open a new item to reject them everywhere including the hash? | PB-20 | None; ask (EV-122) | answered: accept, record, and propose a new backlog item to reject them everywhere, hash included (EV-123) |
| OQ-93 | When a HALB choice falls back to Least Requests: which workers' CPU data counts, and what a worker with no reading does | PB-21 | — | answered: either of the two compared workers; data older than 6 s, or no reading at all, triggers the fallback; this replaces OQ-91's "leave CPU out" (EV-128) |
| OQ-94 | What "Least Requests" means for a fallback choice | PB-21 | — | answered: the existing Least Requests policy over all eligible workers, ties rotating (EV-128) |
| OQ-95 | Who flags runs with fallback above 5% of decisions | PB-21 | — | answered: PB-23's run records; PB-21 only exports the counter `proxy_halb_fallback_total` (EV-128) |
| OQ-96 | Shape of the HALB slow-start ramp inside the two-choice pick (AC-25, NFR-13) | PB-22 | — | answered: linear from 0 to 1 over the window; a ramping worker enters the two-choice draw with weight r(t) = elapsed / window; scoring of the two drawn workers unchanged; no floor (EV-131) |
| OQ-97 | Which workers ramp (AC-25, OQ-58) | PB-22 | — | answered: after a readiness recovery and after a successful passive probe only; the startup set joins at full weight; the "new worker" path waits for the Azure rediscovery item, where workers can first be added (EV-131) |
| OQ-98 | How the slow-start window is configured | PB-22 | — | answered: optional `halb.slow_start_ms`, default 30000, part of `config_hash` (EV-131) |
