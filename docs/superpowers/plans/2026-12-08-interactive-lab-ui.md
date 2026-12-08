# Interactive lab UI Implementation Plan (PB-57)

> **For agentic workers:** execution runs through the `cloudadapt-orchestrator` harness (Orca workers),
> one dispatch per part below. Each worker reads this plan and the spec.

**Goal:** a local page that shows the running `make lab` and lets a viewer change it, which can never
overlap a measured run and never accepts a request from another website.

**Architecture:** one exclusive `flock` that every project entry point takes before touching the lab; a Go
standard-library helper on `127.0.0.1` that runs a fixed set of Docker operations, sends the demo traffic
and reports observed state; a React/TypeScript page that polls the helper once a second.

**Tech Stack:** Go (standard library only for new code; do not change `go.mod`), React, TypeScript, Vite.

**Spec:** `docs/superpowers/specs/2026-12-07-interactive-lab-ui-design.md`

## Global Constraints
- npm packages: only `react`, `react-dom`, `vite`, `@vitejs/plugin-react`, `typescript`, `@types/react`,
  `@types/react-dom` and what they require. Lock file committed. No UI, animation, test or font package.
- No change under `internal/router`, `internal/health`, `internal/metrics`, `cmd/proxy`, `cmd/worker`, `config/`,
  `deploy/`. Nothing in `results/` is written.
- Existing experiment validity rules are not weakened. No test is deleted or loosened.
- Tests never open the real `~/.cloudadapt/lab.lock`: they set `HOME` to a temporary directory and keep
  `GOCACHE`, `GOMODCACHE` and `GOPATH` explicitly.
- Helper address `127.0.0.1:18090` (port flag `-port`; the address itself is not configurable).
- Traffic: 0 to 200 requests/s, off at start. Slow delay 1 to 5000 ms, default 200. `idle_ms` 10000.
- Compose project `cloudadapt`. Services `proxy`, `worker1`, `worker2`, `worker3` only.
- All text in plain English. Nothing on the page is an evaluation result, and the page says so.
- The root `.gitignore` is not edited. `.labui/` holds its own `.gitignore` containing `*`;
  `ui/.gitignore` lists `node_modules/` and `dist/`.

## Review Focus
1. A second actor starts between another actor's check and its action: it must be refused, not interleave.
2. A web page on another origin (including a DNS-rebound name or an iframe) tries any operation: refused, no side effect.
3. The helper is killed during a restart: the next start reports the real state, not the intended one.
4. The proxy or Docker cannot be read: values become "no data", never `0`; dots stop.
5. A double click or two tabs send two restarts at once: the second is refused as busy.

---

## Part A: lab ownership (AC-57, NFR-30)

**Files:** create `internal/lablock/lablock.go`, `internal/lablock/lablock_test.go`, `cmd/lablock/main.go`,
`experiments/lab-lock.sh`, `experiments/analysis/lablock.py`; modify `experiments/pilot.sh`,
`experiments/benchmark.sh`, `experiments/climb.sh`, `experiments/analysis/pb24.py`, `pb50.py`, `pb51.py`,
`pb52.py`, `Makefile` (`lab`, new `lab-down`, `test-integration`), `integration_test.go`, the existing tests that
run these scripts, `experiments/README.md`.

**Interfaces (produced):**
```go
package lablock
const FD = 9
type Info struct{ Kind string; PID int; Checkout string; Started time.Time } // JSON in the lock file, for messages only
type HeldError struct{ Holder Info }                                          // Error() names kind, PID, checkout, start
func Path() (string, error)                                  // $HOME/.cloudadapt/lab.lock; creates the folder, mode 0700
func Acquire(path string, info Info) (*os.File, error)       // non-blocking; descriptor is close-on-exec
func Exec(path string, info Info, argv []string) error       // holds the lock on FD (not close-on-exec), then syscall.Exec
```
CLI: `lablock exec <kind> -- <command> [args...]`; conflict prints the holder and exits 1 without running the command.

- [ ] **A1** Tests, then package. Required cases:
  `TestLabLockExclusive` (second `Acquire` returns `*HeldError` at once);
  `TestLabLockFreedWhenHolderKilled` (child holds, `SIGKILL`, next `Acquire` succeeds);
  `TestLabLockNested` (`Exec` inside `Exec` runs the command);
  `TestLabLockForeignDescriptor` (fd 9 open on another file, or a second open of the lock file while another process
  holds it, does not count as ownership);
  `TestLabLockNotInherited` (a command started by an `Acquire` holder does not receive the descriptor);
  `TestLabExecKeepsExitStatusAndSignals`.
  Must also compile with `GOOS=linux GOARCH=arm64 go vet ./...`.
- [ ] **A2** `experiments/lab-lock.sh`: `hold_lab <kind> <script> [args...]` builds `./cmd/lablock` to a temporary
  name in `$HOME/.cloudadapt/bin`, renames it into place, and execs the script under `lablock exec`. A script that is
  already inside it (same PID) returns at once. `pilot.sh`, `benchmark.sh`, `climb.sh` call it after argument checks
  and before they create any file or call Docker. Long-lived helpers started by a script, and `go build`, get `9>&-`.
- [ ] **A3** `lablock.py`: `hold(kind)` re-execs the driver under the lock unless already held; `pass_fds()` returns
  `(9,)` when held, else `()`. `pb24.py` (`run`, `climb`, not `--dry-run`, not `values`) and the run-starting commands
  of `pb50.py`, `pb51.py`, `pb52.py` call `hold` and pass `pass_fds()` to every child that can start a pilot.
- [ ] **A4** `make lab` and `make lab-down` (`--profile monitoring down --remove-orphans`) run `docker compose` under
  the lock. `make test-integration` runs under the lock and its test first refuses if a Prometheus or Grafana
  container is running (same rule as `pilot.sh`).
- [ ] **A5** Tests for each entry point: with the lock held by another process it exits non-zero, names the holder and
  makes no Docker call and creates no run folder or log; nested campaign runs succeed.
  `Test…Isolation` names for the new ones. `make check` passes while another process holds the real lock.

## Part B: helper (AC-58, AC-59, NFR-31, NFR-18). After Part A.

**Files:** create `cmd/labui/main.go`, `internal/labui/{server,lab,state,traffic}.go` with tests; add `make ui`.

**HTTP contract** (JSON). `GET /api/state`:
```json
{
 "ownership": {"held": true, "problem": "", "detail": ""},
 "read_at": "2026-12-08T10:00:00Z", "busy": "", "last_error": "",
 "proxy": {"process": "running", "policy": "rr", "passive": false, "config": "lab", "metrics_ok": true,
           "window_s": 10, "unrouted_errors": 0},
 "traffic": {"rate": 0, "mix": "mixed", "sent": 0, "ok": 0, "failed": 0, "skipped": 0},
 "workers": [{"name": "worker1", "process": "running", "readiness": "healthy", "not_ready_set": false,
   "capacity": "full", "fault_mode": "none", "delay_ms": null, "fault_active": false, "passive": "off",
   "gets": "yes", "gets_reason": "", "routed": 0, "share": null, "avg_ms": null, "errors": 0}],
 "events": [{"time": "2026-12-08T10:00:00Z", "source": "proxy", "text": "worker2 set aside"}],
 "monitoring": {"grafana": true, "prometheus": true},
 "reset_needed": false
}
```
Enumerations: `problem` `""|conflict|lab_not_running|other_checkout|docker_unavailable`; `process`
`running|stopped|restarting|unknown`; `readiness` `healthy|recovering|unhealthy|null`; `config`
`lab|frozen|unknown`; `fault_mode` `none|slow|errors|null`; `passive` `off|normal|set_aside|being_tried|null`;
`gets` `yes|test_only|no|fail_open|null`. Anything not observed is `null`, never `0` or a guess.
`routed` is the change in `proxy_routing_decisions_total` over the window; `share` is it over all workers'
`routed` (`null` when that sum is 0); `avg_ms` is the change of duration sum over count (`null` when count is 0).
A new proxy process start discards the window.

`POST` (all take and return JSON; reply `{"ok":true,"note":"..."}` or `{"error":"..."}`):

| Path | Body | Effect |
|---|---|---|
| `/api/traffic` | `{"rate":0..200,"mix":"light\|cpu\|io\|mixed"}` | mixed is 70 light / 20 cpu / 10 io |
| `/api/proxy` | `{"policy":"rr\|wrr\|lr\|lrt\|lrt-decay\|p2c\|halb","passive":bool}` | recreate `proxy` |
| `/api/worker` | `{"worker":"worker1\|2\|3","action":"stop\|start\|not_ready\|ready"}` | compose stop / start / `kill -s SIGUSR1` / `SIGUSR2` |
| `/api/fault` | `{"worker":…,"fault":"slow\|errors\|off","delay_ms":1..5000}` (`delay_ms` only for slow) | if the running worker has that mode and delay: signal `SIGALRM`; else write its settings, recreate, wait for `/healthz`, signal. off: `SIGVTALRM` |
| `/api/capacity` | `{"worker":…,"capacity":"full\|half\|quarter"}` | recreate with `cpus` unset / 0.5 / 0.25, keeping its fault mode, fault inactive |
| `/api/reset` | `{"confirm":true}` | stop traffic; recreate `proxy` and the three workers from `deploy/compose.yaml` alone with `ASSIGNMENT_LOG=true` (that is `make lab`: `rr`, passive off, `config/proxy.compose.json`, no faults, full capacity) |
| `/api/retry` | `{}` | try ownership again |

**Operation rules**
- [ ] **B1 Guards** (`server.go`), tests first (`TestLabUIGuards…`): listener is `127.0.0.1` only; every request needs
  `Host` equal to `127.0.0.1:<port>` or `localhost:<port>`; every `POST` needs `Origin` equal to `http://<that Host>`,
  `Content-Type: application/json`, and `Sec-Fetch-Site` absent or `same-origin`; other methods rejected; `GET` has no
  side effect; body at most 1 KiB, one JSON object, unknown or duplicate keys rejected (`internal/jsonkeys`); no CORS
  headers; `Content-Security-Policy: default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'`,
  `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`; static files only from `ui/dist`, no directory listing.
  A rejected request calls no Docker command.
- [ ] **B2 Ownership**: `lablock.Acquire` at start (kind `lab UI`). Holding it, require containers for `proxy` and the
  three workers in project `cloudadapt` whose `com.docker.compose.project.working_dir` is this checkout's `deploy`;
  otherwise release the lock and report the problem. Without ownership every operation except `/api/retry` returns 409
  and nothing runs. Check the project label again before each operation. Mutating Docker commands inherit the lock
  descriptor (`ExtraFiles`) so a killed helper's half-done operation still excludes others; read-only ones do not.
- [ ] **B3 Commands** (`lab.go`): fixed `docker` path found at start; argument lists built from constants and the
  validated enumerations only, no shell; child environment limited to `PATH`, `HOME`, `TMPDIR`, `DOCKER_HOST`,
  `DOCKER_CONTEXT`, `DOCKER_CONFIG` plus `ASSIGNMENT_LOG` where stated; `compose --env-file /dev/null -p cloudadapt
  -f <root>/deploy/compose.yaml [-f <root>/.labui/<service>.override.json]`; recreate is
  `up -d --no-deps --no-build --force-recreate <service>`; each command has a timeout. One operation at a time; a second
  returns 409 `busy`. Overrides and worker settings are JSON written under `.labui/` with absolute paths.
  Worker settings are `config/worker.json` plus `workload_fault` (`{"profile":"slowdown","delay_ms":N}` or
  `{"profile":"error"}`). The proxy override sets command `-policy P -seed 1 -assignment-log=false` and mounts,
  read-only, one frozen file: passive on `config/frozen/proxy.json`, off `config/frozen/proxy-passive-off.json`; for
  `lrt-decay` `proxy-lrt-decay.json` / `proxy-lrt-decay-passive-off.json`. No file under `config/` is written.
- [ ] **B4 Observation** (`state.go`): sample once a second. Process, capacity (`NanoCpus`), policy (command) and
  mounted settings from `docker inspect`; readiness and counters from `http://127.0.0.1:18080/metrics`; fault and
  not-ready facts from that worker's log since its current start; passive facts from the proxy log events since its
  current start (order by `seq`). `config` is `frozen` when a frozen file is mounted, `lab` for
  `config/proxy.compose.json`. `reset_needed` when anything differs from the `make lab` defaults.
  **`gets`** follows `internal/router/passive.go`: only `recovering|healthy` workers are candidates; passive off: every
  candidate `yes`; passive on: a half-open candidate `test_only` while another candidate is not half-open; closed
  candidates `yes`; ejected candidates `no` while any candidate is closed; with none closed the pool the router would
  use is `fail_open`. `TestLabUIGetsMatchesRouter` drives the real `router.NewProxy` with passive health through
  these cases, feeds its events to the tracker and compares with where requests really go. If the code disagrees with
  this sentence, the code wins: report it.
- [ ] **B5 Traffic** (`traffic.go`): fixed URLs `http://127.0.0.1:18080/{light,cpu,io}`, at most 64 in flight (excess
  counted `skipped`), 20 s timeout, no redirects. Off at start; stopped by reset, by shutdown (SIGINT, SIGTERM,
  SIGHUP) and whenever ownership is not held. Shutdown stops traffic first, then waits for a running operation.
- [ ] **B6** `TestLabUIStateShape` pins the JSON field names above against a golden document. `make ui`:
  `npm --prefix ui ci`, `npm --prefix ui run build`, `go build -o .labui/bin/labui ./cmd/labui`, run it from the root.
- No open-request number (not verified; spec). No editing of weights, timeouts, seed or HALB values.

## Part C: page (AC-60). Parallel with B; consumes the contract above.

**Files:** create `ui/` (`package.json`, `package-lock.json`, `tsconfig.json`, `vite.config.ts`, `index.html`,
`src/**`, `.gitignore`, `go.mod` with `module cloudadapt-ui-assets` so Go tools skip the folder).
`npm run build` is `tsc --noEmit && vite build`.

- [ ] **C1** Layout from the spec: header (brand, lab status, "Local demo, not an evaluation", Reset); control bar
  (seven methods, passive health switch); topology canvas (traffic, proxy, three workers, SVG flows) as most of the
  screen; one inspector for the selected part; collapsible bottom panel (event timeline; Grafana `:13000`, Prometheus
  `:19090`, raw numbers `:18080/metrics`, repo documents on GitHub). Dark navy, restrained cyan, one type and spacing
  scale as CSS variables, system fonts, few boxes.
- [ ] **C2** Worker card shows only `gets` with its reason plus a mark for each abnormal fact; the inspector shows the
  five facts separately (process, readiness, workload fault, passive health, gets requests), capacity, numbers and
  controls. No combined health light. State is never colour alone (text or shape too). `null` renders as "no data".
- [ ] **C3** Each element has **What it is**, **What changing it does**, **What to watch**, opened on demand. Method
  limits are copied from the spec table, except Weighted ("All weights are 1 here, so it behaves like Round Robin")
  and HALB ("Hybrid Adaptive Load Balancer. Uses the calibrated values frozen in PB-24 once chosen here. No result
  shows it is better."). The `config` field decides the HALB label: `lab` says the values are provisional.
- [ ] **C4** Dots only from `routed` changes, capped for drawing and labelled as a sample; none when `metrics_ok` is
  false, with the last read time shown. `prefers-reduced-motion`: no moving dots, static widths by `share`.
- [ ] **C5** A change shows as pending until the state shows it; a failed operation shows its error; controls are
  disabled with the reason while busy or without ownership. Ownership problems replace the page with one screen with
  the fix and "Try again". Reset opens a confirmation listing what it does. Traffic control reads off at start.
  A restarting operation says what is restarting and that replies pause.
- [ ] **C6** Keyboard reachable, visible focus, labelled controls, dialog traps focus and closes on Escape; usable
  from 1024 px wide, no horizontal scroll at 390 px. No external request of any kind (CSP is `default-src 'self'`:
  no inline script or `<style>`, no web fonts).

## Part D: verification (planner, QA, adversarial, review)
- [ ] `make check`; `go test -race ./internal/lablock/... ./internal/labui/...`; `gofmt -l .` empty with
  `ui/node_modules` present.
- [ ] Real lab: `make lab`, `make ui`; each operation observed in `/api/state`; `pilot.sh`, `make lab` and
  `benchmark.sh` refused while the helper runs; helper refused while another process holds the lock; hostile
  `Host`/`Origin` requests change nothing; the 200 requests/s cap checked on the real lab.
- [ ] Screenshots of: normal with traffic, selected worker, stopped worker, not ready, slow, errors, set aside by
  passive health, recovering, proxy restarting, traffic off at start, no data, ownership conflict, reset
  confirmation, narrow window. Inspected; defects fixed.
- [ ] README: how to start, stop and what it is not. Evidence, backlog, traceability, state, system notes.
