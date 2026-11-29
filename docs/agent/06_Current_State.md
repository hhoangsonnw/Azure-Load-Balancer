# 06 Current State

Update at the end of every session. This is the first place an agent looks to know where the work stands.

**Last updated:** 2026-11-29 (PB-17 blocked on branch `pb-17-run-record`, EV-84)
**Phase:** P0 done (EV-01, EV-02). Phase 1 in progress; the P1.1 exit criterion is met (EV-41). Gate 1 in force: no Azure spend (NFR-21).
**Next ready item:** PB-17 is `blocked` on a script hang (OQ-67, EV-84); its work is on branch `pb-17-run-record`, not merged. PB-18 and PB-53 (forwarding deadline, unblocked by EV-77) are ready; branch each from `main`. PB-47 and PB-54 wait for PB-17. PB-48 follows PB-53; PB-49 needs PB-17, OQ-51 and OQ-14; PB-20 needs OQ-46. Push or merge only on the owner's word.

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
- Baseline policies (EV-52, EV-53): `-policy rr` (default), `wrr` (`SmoothWRR`, optional backend `weight`, omitted 1; a fresh cycle whenever the eligible set changes), `lr` (`NewLeastRequests(registry)`, fewest in-flight, rotating ties). Compose: `POLICY=lr docker compose ... up`. No end-to-end request deadline yet (OQ-23; revisit before failure experiments).
- `lrt` and `p2c` (EV-54, EV-58): `-policy lrt` (EWMA of successful full replies per backend and class, factor `lrt_ewma_alpha`, default 0.2) and `p2c` (`-seed`, default 1); the proxy feeds samples through the optional `LatencyObserver`.
- **Known `lrt` limitations, open (EV-56, PB-48 to PB-52):** a backend that only fails stays "fastest" (F-A); a fast backend that starts failing keeps its average (F-B); a slower-measured backend is never remeasured (F-C). Do not use `lrt` results as a final baseline until resolved. Design (approved, EV-77; not implemented): `docs/adr/ADR-11-passive-health.md`; pilot: `docs/research/2026-11-29-pb50-pilot-plan.md`.
- k6 (EV-51): `experiments/k6/light.js`, run with `-e RATE= -e DURATION= -e VUS=` and `--summary-export=results/raw/<name>.json` against the lab proxy; two learning runs are in `results/raw/`. No CSV run record, generator-CPU measurement or validity rule yet (PB-17).
- Pilot procedure (EV-80): `experiments/README.md`; `RATE=200 DURATION=60s VUS=50 experiments/pilot.sh <name>` recreates the lab, runs `experiments/k6/pilot.js` in the Compose `k6` service (profile `pilot`) and writes `results/raw/<name>-env.json` and `-summary.json`, never overwriting. CPU pins: k6 0-1, proxy 2, workers 3/4/5, 6-7 unused (Docker Desktop 8 CPUs / 8 GiB, not enforced by the script). Warm-up 30 s default; fewer than 10,000 measured successes exits 99. Use a run only if `k6_exit_code` is 0, five containers have a cpuset and the four services are `running`. Read only `{scenario:measure}` counts: their `rate` field is averaged over the whole run. A worker excluded by health checks while still running is not detected.
- No Prometheus/Grafana. The P0 test VM was deleted; whether any resource remains in Azure is unchecked (OQ-04).

## What does not exist yet (do not assume it does)
- HALB, backend failure ejection, metrics on the proxy, any experiment results. `make lab` is a stub that exits 1.

## Last session
- 2026-11-27: blueprint v3 finished; P0 Azure check done; agent pack written from blueprint v3 and the owner interview (EV-03 to EV-13).
- 2026-11-28: harness set up on branch `harness-setup` (EV-16, EV-17). PB-01 stays next and is owner-led.
- 2026-11-28: PB-01 done (AC-01, EV-18).
- 2026-11-28: PB-02 done (AC-02, EV-20, EV-21); first harness run.
- 2026-11-28: PB-03 done (AC-03, EV-22), owner-led.
- 2026-11-28: PB-04 done (AC-04, EV-24, EV-25). Codex needed a one-time hooks-trust approval after the trail install.
- 2026-11-28: PB-05 done (AC-05, EV-26, EV-27). Owner picked signals for the fault flag and kept the empty 404/405 contract after review.
- 2026-11-28: PB-06 done (AC-06, EV-28, EV-29). OQ-02 answered (high-range loopback ports).
- 2026-11-28: PB-07 done (AC-07, EV-30). OQ-15 and OQ-16 added for PB-09 and PB-08. Codex's update banner can block a worker before the task is injected: retry with `--retry-of --task`.
- 2026-11-28: design assessment (EV-31). Added PB-47 weak-worker pilot (AC-42, ADR-10, EV-32); it gates PB-24. EV-33: idle-connection limit added to PB-09 / AC-10 (OQ-17), Prequal cited in blueprint §04, two-step HALB deferred (OQ-18), Peak EWMA skipped until after PB-15.
- 2026-11-28: PB-08 done (AC-08, EV-34, EV-35). Risky-tier run: review found a 101-reply hang and a proxy-env false positive that QA and adversarial tests missed.
- 2026-11-28: PB-09 done (AC-10, EV-36, EV-37).
- 2026-11-28: PB-10 done (AC-11, EV-38, EV-39). Risky-tier run passed first time; OQ-22 and OQ-23 raised.
- 2026-11-28: PB-11 done (AC-09, EV-40, EV-41). P1.1 exit met; review asked for one README fix, then PASS.
- 2026-11-28: PB-12 done (AC-12, EV-42). P1.1 complete (PB-01 to PB-12). Estimates are reference only; progress is judged by output.
- 2026-11-28: owner-requested P1.1 audit (EV-43), four decisions (EV-44), corrections (EV-45); fixes on branch `audit-p1.1`.
- 2026-11-29: P1.1 audit closed after two fix rounds, READY TO MERGE (EV-46, EV-49, EV-50). Open and non-blocking: audit F-07, F-25.
- 2026-11-29: PB-13 done (AC-13, EV-51). The owner asked the agent to write and run the k6 script.
- 2026-11-29: PB-14 done (AC-14, EV-52, EV-53). QA found weighted Round Robin drifting after health changes; fixed and re-checked.
- 2026-11-29: PB-15 done (AC-15, EV-54 to EV-58). Review found `lrt` failure handling gaps; owner deferred them to PB-48 before the freeze.
- 2026-11-29: owner approved the failure-handling direction with refinements (EV-59); design revised on branch `pb-48-passive-health-design` (documents only, EV-60, EV-61).
- 2026-11-29: review of the passive-health revision returned FIX (16 defects); documents corrected, OQ-50 to OQ-52 added (EV-62, EV-63). Nothing implemented.
- 2026-11-29: owner decided OQ-43, OQ-44, OQ-50 and OQ-52 and set direction on OQ-45 to OQ-48 and OQ-51 (EV-64); design, pilot plan and backlog revised, PB-53 and PB-54 added. Deadline and signal behaviour measured (EV-65). Nothing implemented.
- 2026-11-29: second independent review of the revised design (806f8e2) returned BLOCK: two source conflicts (OQ-54, OQ-55) and 13 new defects (EV-66). Design documents not changed after the review; ADR-11 §13, AC-51 and NFR-29 hold two known wrong statements.
- 2026-11-29: owner accepted the BLOCK verdict and decided OQ-53 to OQ-56 and the deadline, fail-open and recording rules (EV-67); design, pilot plan and criteria revised, AC-53 to AC-55 added, OQ-57 raised; timers and signals measured (EV-68). Scope frozen; nothing implemented.
- 2026-11-29: third independent review of 23a64c2 returned FIX: no blocker, 6 major and 8 minor findings (EV-69). Design documents not changed after the review; the text on stalled and unread uploads (ADR-11 §13, AC-51) and pilot plan §4 and §7.3 are known wrong or undecidable.
- 2026-11-29: owner answered the five questions and ordered the third-review fixes (EV-70); design, pilot plan and criteria corrected, upload behaviour measured on macOS and Linux (EV-71). Nothing implemented.
- 2026-11-29: narrow re-review of 0f1df36 returned FIX (2 major, 6 minor, EV-72); corrected, with the E07 origin and the transmission signal checked (EV-73). Nothing implemented.
- 2026-11-29: owner approved OQ-49 at d7561e1 (EV-77); PB-53 and PB-48 unblocked. Approval marks updated; no other content changed. Nothing implemented.
- 2026-11-29: owner ordered the merge of PB-15 and then the design branch into `main`; both fast-forwards, not pushed (EV-78).
- 2026-11-29: PB-16 done (AC-16, EV-79, EV-80). Two review FIX rounds, then one fallback round and PASS.
- 2026-11-29: owner ordered the merge of PB-16 into `main` and the cleanup of its temporary worktrees and branches; no push ordered (EV-81).
- 2026-11-30: PB-17 blocked after two review FIX rounds and the fallback round: the pilot script can hang after k6 (EV-84).

## Open questions
Agents: do not guess the answer. Use the default only if one is stated; otherwise ask.

| ID | Question | Needed by | Default if unanswered | Status |
|---|---|---|---|---|
| OQ-01 | Real Go module path / GitHub repo name | PB-02 | None; ask (placeholder `github.com/OWNER/cloudadapt`, OR-01) | answered: `github.com/hhoangsonnw/Azure-Load-Balancer` (EV-19) |
| OQ-02 | Port numbers for proxy, workers, Prometheus, Grafana | PB-06 | Agent proposes in PB-06; owner confirms | answered: host 127.0.0.1 proxy 18080, workers 18081–18083 (container :8080), Prometheus 19090, Grafana 13000 (EV-28) |
| OQ-03 | How the proxy gets each worker's CPU sample and its age | PB-19 | Agent proposes options in PB-19; owner picks | open |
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
| OQ-15 | What does the proxy return for a request whose route is not in the route-to-class mapping (404, or a default class)? | PB-09 | None; ask. PB-07 `Classify` only reports not-mapped | answered: the proxy returns 404 with an empty body and contacts no worker (EV-34) |
| OQ-16 | Initial eligibility of a configured backend before its first readiness probe (eligible, or not until 2 successes)? | PB-08 | None; ask. PB-07 registry starts not eligible (fail closed) until the caller sets it | answered: not eligible until 2 consecutive successful readiness probes (EV-34) |
| OQ-17 | Idle connections per backend in the proxy transport (config value; Go's default is 2 per host) | PB-09 | None; ask (EV-33) | answered: 100 idle connections per backend (EV-36) |
| OQ-18 | Keep the §04 weighted-sum HALB, or switch to a two-step rule (hot/cold on cost-weighted active work, then latency) with CPU as an RQ2 ablation? Decide before any evaluation run | PB-20 | Keep the §04 weighted sum (EV-33) | open |
| OQ-19 | Proxy server and transport timeout values | PB-09 | None; ask | answered: read header 5 s, read 10 s, write 30 s, idle 60 s; dial 1 s, response header 10 s, idle connection 30 s (EV-36) |
| OQ-20 | Largest request body the proxy accepts | PB-09 | None; ask | answered: 1 MiB, then 413 (EV-36) |
| OQ-21 | What does PB-10 store per backend: in-flight request count (AC-11, AC-14, AC-15), or also §04 cost units (1/4/2 per class, used by HALB)? | PB-10 | None; ask | answered: in-flight request count only; PB-20 adds cost units (EV-38) |
| OQ-22 | An early upstream reply (e.g. 413) stays buffered while a known-length upload is incomplete, until the upload ends or the server read timeout (10 s) passes (Go `ReverseProxy` body close; PB-09 path, no AC covers it). Fix, or accept? | PB-24 | None; ask (EV-39) | open |
| OQ-23 | An upstream that stalls mid-body keeps its active count raised for as long as the client stays connected; the server write timeout does not end it. Add an end-to-end request deadline (and what value)? | PB-14 | None; ask (EV-39) | answered: revisited; 15 s overall forwarding deadline, initial provisional default, PB-53 (EV-64, EV-67) |
| OQ-24 | How does the proxy run in the lab: on the host (as now) or as a Compose service (§06 pins a proxy container for evaluation runs)? | PB-11 | None; ask | answered: Compose service, container port 8080, published 127.0.0.1:18080, own config with service names (EV-40) |
| OQ-25 | What request rate is AC-09 "light load", and how long does the test keep sending after the stop? | PB-11 | None; ask | answered: 20 requests/s to /light (one every 50 ms) until 10 s after the stop (EV-40) |
| OQ-26 | How are the remaining Phase 1 estimates revised, given that recorded actuals are agent session wall-clock (stated from PB-05 on only)? | PB-12 | None; ask | answered: time is reference only, output and progress matter; agent's reading: no estimate changed (EV-42) |
| OQ-27 | Do later items record the owner's own hours as well as agent wall-clock? | PB-12 | None; ask | answered: no (EV-42) |
| OQ-28 | Audit F-02, F-09, F-10, F-11, F-12: change the wording, Verify cells and table format of AC-05..AC-12, AC-14..AC-20, AC-36 and NFR-11 to match what was built? | Audit fixes | None; ask (EV-43) | answered: approve all wording fixes (EV-44) |
| OQ-29 | Audit F-03, F-06, F-07, F-17, F-18: clarify the done rule for items without code, approval of a module's dependencies, the harness review routes, and the push-prompt text? | PB-13 | None; ask (EV-43) | answered: all four approved (EV-44) |
| OQ-30 | Audit F-01, F-08: is the AC-09 test tightened only, or must the proxy record each request's backend assignment now? | Audit fixes | None; ask (EV-43) | answered: tighten the test now; assignment recording in PB-18 (EV-44) |
| OQ-31 | Audit F-21, F-29: edit the blueprint drill text and the non-English subtitle? | Audit fixes | None; ask (EV-43) | answered: fix both (EV-44) |
| OQ-32 | Verification N-02: how must the AC-09 test check that the load was spread through t0 + 10 s, not just counted per 5 s window? | Audit fixes | None; ask (EV-47) | answered: at least 19 requests in every 1 s slot from the stop to 10 s (EV-48) |
| OQ-33 | Verification N-03: add the deferred backend-assignment evidence to AC-19 (PB-18)? | PB-18 | None; ask (EV-47) | answered: added to AC-19 (EV-48) |
| OQ-34 | Verification F-17: commit the owner's `.claude/settings.json` change (push and merge prompts removed)? | Audit fixes | None; ask (EV-47) | answered: commit it (EV-48) |
| OQ-35 | PB-13 learning run: arrival rate, duration and pre-allocated VUs (no document gives them) | PB-13 | Owner picks while doing PB-13 and records them in the evidence | answered: 20 requests/s, 30 s, 10 VUs; forced-drop run 500 requests/s, 1 VU, 5 s (EV-51) |
| OQ-36 | Smooth weighted RR: where are the fixed capacity weights set, and what values does the lab use? | PB-14 | None; ask | answered: optional `weight` per backend in the proxy config, omitted means 1 (EV-52) |
| OQ-37 | Does PB-14 add a way to choose the proxy's policy at run time (today Round Robin is fixed in `cmd/proxy`)? | PB-14 | None; ask | answered: `-policy` flag, `rr` (default), `wrr`, `lr` (EV-52) |
| OQ-38 | Least Response Time: what is one latency sample, and do failed requests count? | PB-15 | None; ask | answered: full reply, forwarding to copy complete; errors, cancels and 5xx not counted (EV-54) |
| OQ-39 | Least Response Time: one latency average per backend, or per backend and request class? | PB-15 | None; ask | answered: one average per backend and request class (EV-54) |
| OQ-40 | Least Response Time: how is a backend with no sample yet ranked? | PB-15 | None; ask | answered: no sample counts as fastest, fewer active requests among them; no idle decay (EV-54) |
| OQ-41 | Where are the EWMA factor (0.2, swept on pilots) and the P2C random seed set, and what is the seed default? | PB-15 | None; ask | answered: optional factor in the proxy config, default 0.2; `-seed` flag, default 1, recorded per run (EV-54) |
| OQ-42 | Failure handling and recovery (EV-56): shared passive ejection for all six policies or `lrt` only; the failure definition; parameter candidates and the pilot selection rule; a new worker fault mode; ejection counts in the run record (changes §07); any renamed `lrt` variant. Report §7. The HALB interaction must be decided before PB-20 | PB-20 (HALB interaction), PB-24 (all) | None; ask. Temporary: `lrt` stays as built (EV-55) | answered: shared passive health approved in direction, with refinements (EV-59); revised design approved with OQ-49 (EV-77) |
| OQ-43 | ADR-11 U-1: does an ejected backend that is not actively ready still use the ejection cap? | PB-48 | None; ask. Proposed: yes | answered: counts toward the cap; limitation L-1 accepted (EV-64, EV-67) |
| OQ-44 | ADR-11 U-2: with no end-to-end deadline (OQ-23), a backend that stalls mid-reply is never ejected and a hung probe holds it HALF-OPEN: probe deadline, request deadline, or accept? | PB-48 | None; ask | answered: forwarding deadline for all requests, 15 s provisional (EV-67); attribution rules approved (EV-77) |
| OQ-45 | ADR-11 U-3: approve the proposed points (refused 101 neutral; fail-open outcomes ignored for state but seen by E; probe outcome applied while not ready; `lrt` observes probes; fail-open traffic to a HALF-OPEN backend during its probe; claim order with several HALF-OPEN; first upstream failure wins; no outcome without RoundTrip) | PB-48 | None; ask | answered in principle (EV-64); exact rules of ADR-11 §4 to §6 approved (EV-77) |
| OQ-46 | Approve the error-term rules of ADR-11 §9: no estimate until a first sample, which sets it, discarded after 10 s idle, term omitted when either candidate lacks one, all success and failure samples counted, one pool EWMA, meaning of off and its field `halb.error_awareness`; this replaces §04's conservative defaults for E | PB-20 | None; ask | open; smallest rules proposed (EV-67) |
| OQ-47 | Approve the pilot-plan §3 load values (before PB-54) and the §4 to §8 values and rules (before PB-50): duration formula and ranges of `o` and `u` (PF2 variation and the 70 s minimum already approved), faulted worker, exposure rule, `lrt` in PF5, F and R, tests X-1 to X-5, the tie and inconsistency rules, repetitions, and the PB-52 pass rule including plain `lrt` out of PF3 there | PB-54 | None; ask | open; concrete proposals made (EV-67) |
| OQ-48 | Enhanced latency baseline: exploration interval, n, W, share threshold s, P95 tolerance T, evaluation budget, PF4 delay and timing, and the decay parameters if that design is compared | PB-51 | None; ask | open; deferred until PB-51 |
| OQ-49 | Approve every [P] item of ADR-11 outside OQ-46, OQ-47 and OQ-51 (with limitations L-3 to L-9 and L-11 to L-14), the proposed clauses of NFR-03, NFR-04, NFR-12, NFR-27 to NFR-29, AC-25, AC-27, AC-29, AC-30 and AC-43 to AC-55 (parts gated by OQ-46, OQ-47 and OQ-51 excepted), the blueprint and epic text marked pending, and PB-20, PB-22, PB-24, PB-28, PB-29 and PB-48 to PB-54 as revised | PB-53 | No implementation without approval (EV-59) | answered: approved at d7561e1 (EV-77) |
| OQ-50 | PF5 (all backends fail), and possibly PF1, cannot reach NFR-02's 10,000 successful requests per pilot run: which length and validity rule applies to fault runs? | PB-50 | None; ask (EV-62) | answered: fixed duration and rate for PF5 (EV-64), extended to PF1 and PF2 by OQ-55 (EV-67) |
| OQ-51 | Approve the workload-fault signal pair (proposed SIGALRM on, SIGVTALRM off; SIGHUP would change termination behaviour), the error-count burst method and the worker's signal and count log lines | PB-49 | None; ask (EV-63) | open; candidates only (EV-67), pair measured (EV-68) |
| OQ-52 | ADR-11 U-5: does HALF-OPEN to CLOSED start the ~30 s slow start of blueprint §04 and AC-25? | PB-48 | None; ask (EV-63) | answered: HALB ramps after a successful probe and after readiness recovery; baselines unchanged (EV-64, EV-67) |
| OQ-53 | Does the readiness slow start of NFR-13, AC-25 and blueprint §04 apply to the five baselines, or only to HALB? | PB-22 | None; ask (EV-64) | answered: HALB only; the five baselines select as ordinary (EV-67) |
| OQ-54 | Is passive health on in the frozen evaluation configuration? AC-49 implies yes; it also changes what E07 detection measures; if on, are ejection counts reported for every E05 run behind H1? | OQ-49 | None; ask (EV-64) | answered: on in the primary configuration with identical settings; events for every E05 run; matched off runs if ejection affects E05 (EV-67) |
| OQ-55 | PF1 and PF2 cannot reach NFR-02's 10,000 successful requests under `lrt` with passive health off, because the broken backend is never sampled (EV-56 F-A): extend the fixed duration and rate rule to these runs, or drop those cells? | OQ-49 | None; ask (EV-66) | answered: fixed duration, rate, fault timing and paired seeds for all PF1 and PF2 configurations (EV-67) |
| OQ-56 | Enhanced latency baseline: is the `lrt` factor swept before PB-51's inclusion decision or is the decision made at 0.2, and does an included variant join the formal evaluation scenarios? | PB-51 | None; ask (EV-66) | answered: factor 0.2, no dependency on PB-24; an included variant runs the scenarios plain `lrt` runs; PB-52 depends on PB-51 (EV-67) |
| OQ-57 | An included latency variant is evaluated at factor 0.2, while the blueprint sweeps plain `lrt`'s factor on later pilots: in formal runs, do both keep 0.2, or may they differ (reported as a confound)? | PB-24 | None; ask (EV-67) | open |
| OQ-58 | Does only HALB ramp a newly added or replacement worker, or does every policy? | PB-22 | None; ask (EV-69) | answered: only HALB ramps a newly added worker, with the PB-22 mechanism (EV-70) |
| OQ-59 | With passive health on, what does `detection_s` measure in E07: readiness exclusion, passive ejection, or the first of both? | PB-24 | None; ask (EV-69) | answered: detection_s is active-readiness exclusion; passive ejection and effective exclusion recorded separately (EV-70); origins and representation approved (EV-77) |
| OQ-60 | Where does k6 run in pilot runs: a Compose service pinned to its own CPUs (new image `grafana/k6:2.4.0`), or on the macOS host, unpinned? | PB-16 | None; ask | answered: Compose service pinned to its own CPUs; image `grafana/k6:2.4.0` approved (EV-79) |
| OQ-61 | Warm-up length for pilot runs inside the 30–60 s of NFR-02 | PB-16 | None; ask | answered: 30 s (EV-79) |
| OQ-62 | Offered rate, measured duration and pre-allocated VUs of the PB-16 verification pilot run | PB-16 | None; ask | answered: 200 requests/s, 60 s measured, 50 pre-allocated VUs (EV-79) |
| OQ-63 | Generator CPU rule (NFR-01): 80% of which CPU capacity, and judged on which statistic of the samples? | PB-17 | None; ask | answered: any sample above 80% of k6's two CPUs (160% in docker stats) in the measured phase invalidates; mean and peak recorded (EV-82) |
| OQ-64 | What does `config_hash` cover? | PB-17 | None; ask | answered: the proxy and worker config files only (EV-82) |
| OQ-65 | A run made with uncommitted changes in what it uses: what is recorded in `git_commit`, and is the run valid? | PB-17 | None; ask | answered: `-dirty` suffix and run_valid = false (EV-82) |
| OQ-66 | Where do the CSV row, raw k6 output and event log of a run go (changes the PB-16 output paths)? | PB-17 | None; ask | answered: folder per run `results/raw/<run_id>/`, one row in `results/runs.csv` (EV-82) |
| OQ-67 | PB-17 is blocked: `experiments/pilot.sh` can hang after k6 (a stopped child, 1 of 30 loaded test runs, EV-84), after the one fallback round. How to proceed? | PB-17 | None; ask | open |
| OQ-68 | A `docker stats` call that hangs until the measured phase ends leaves part of it unsampled and the run still valid (review of PB-17). Add a limit (call time, gap or sample count), and what value? | PB-24 | Keep EV-83: no minimum, the sample count is recorded | open |
