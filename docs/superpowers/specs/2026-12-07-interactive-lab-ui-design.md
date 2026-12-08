# Interactive lab page: design

Date: 2026-12-07. Status: **approved by the owner on 2026-12-07 with revisions** (written in below). The visual design is
**not yet approved**: the screens have not been rendered and reviewed. No backlog item yet.
Risk tier for the build: **risky** (owner). Separate from PB-24 and the frozen research configuration.

## Intent
Someone curious about this project clones the repo, follows the instructions, and opens a page on
their own computer. They see requests flow through the proxy to three workers, change things, and
understand what happened. The page uses the real lab, not a simulation.

## Goals
- Show the proxy, three described workers and live routing.
- Switch routing method and adjust the controls below.
- Explain every element: **What it is**, **What changing it does**, **What to watch**.
- Link to Grafana, Prometheus, the proxy's raw numbers and the repo documents.

## Non-goals
- No public or hosted version (for now). No access from the network.
- No change to the proxy or worker code.
- No HALB tuning values, `lrt` memory factor, worker weights, timeouts, size limits or seed.
- Nothing shown on the page is an evaluation result, and the page says so.

## It has failed if
- A newcomer cannot tell what a control does or what changed after using it.
- Using the page changes a measured run, or any file under `config/`, `cmd/`, `internal/`,
  `deploy/` or `experiments/` while it runs.
- Another website open in the viewer's browser can operate the lab.

## Approaches
| Approach | Trade-off | Result |
|---|---|---|
| A. Go helper + one plain HTML page | No new tools; animation and layout hand-built. | Recommended by Claude. |
| B. Go helper + React app | Easier rich screens; adds Node.js and npm packages. | **Picked by the owner.** |
| C. Everything in Docker | One command; the page's container gets full control of Docker. | Rejected. |

## Parts
- **Helper** (Go, standard library): serves the built page, reads the lab, sends the traffic and
  runs the Docker commands. Listens on `127.0.0.1` only.
- **Page** (React, TypeScript; owner approved 2026-12-07): draws the lab and the controls. Talks only
  to the helper. Vite does not check types, so `make ui` also runs `tsc --noEmit`. A Go test covers
  the shape of what the helper sends.
- **Start**: `make lab`, then `make ui`; `make ui` builds the page and starts the helper.

## Visual direction
The owner's mockup is a reference, not a specification; the repository decides labels, numbers and
descriptions. Dark navy with restrained cyan; generous whitespace; one type scale and one set of
spacing and border tokens. The live topology is the centre of the screen. Few cards, badges,
gradients and effects. Detail is revealed on demand. No component or animation library.

## Layout
1. **Header:** brand, lab status, "local demo, not an evaluation", Reset.
2. **Control bar:** the seven methods and the passive health switch.
3. **Topology canvas:** traffic source, proxy, three workers, animated flows. Most of the screen.
4. **Inspector:** settings and explanations for the one selected part (traffic, proxy or worker).
   A selected worker shows capacity, readiness, fault settings and detailed numbers.
5. **Bottom panel:** collapsible event timeline; Grafana, Prometheus, raw numbers, documents.

## Worker state: five separate facts
A worker never has one combined "health" light.

| Fact | Values | Observed from |
|---|---|---|
| Process | running, stopped, restarting | Docker |
| Active readiness | healthy, recovering, unhealthy | `proxy_backend_state` |
| Workload fault | none, slow, errors | worker log `workload_fault_activate` / `deactivate` |
| Passive health | off, normal, set aside, being tried | proxy passive events |
| Gets requests | yes, one test request, no (with reason), yes by fail-open | **derived**, see below |

"Not ready" is a cause set by the viewer (worker `/readyz` fails); it shows under active readiness.

**Gets requests**, as read from `internal/router/passive.go` and `internal/health/checker.go`:
1. Only workers that are `recovering` or `healthy` are candidates; with none, the proxy answers 503.
2. With passive health on, a worker being tried gets one test request at a time.
3. Otherwise normal workers are chosen. If no candidate is normal, the proxy **fails open** and uses
   set-aside workers anyway.
4. A stopped process stays a candidate until two checks fail.

It is derived, so it must be tested against the router before it is shown, and the observed share is
shown beside it. Passive health can also refuse to set a worker aside (`ejection_blocked`).

The topology card shows only "gets requests" with its reason, plus a mark for each fact that is not
normal. The inspector shows all five.

## Honesty rules
- A change shows as pending until observed; a failed operation shows its error.
- Missing data shows as "—" or "no data", never `0`. If the proxy cannot be read, dots stop and the
  page shows when it last read.
- State is never shown by colour alone.
- Dots are drawn from the change in `proxy_routing_decisions_total` per worker; no change, no dots.
- Transitions are short; `prefers-reduced-motion` stops moving dots and shows shares as static widths.

## Numbers shown
| Number | Definition and limit |
|---|---|
| Share | Requests routed to the worker in the last window, over all routed. |
| Average reply time | Change of `proxy_request_duration_seconds` sum over count. Includes failed replies. No percentile: the smallest bucket is 5 ms. |
| Errors | `proxy_requests_total` by `code`. |
| Open requests | Shown only if a test proves routed minus finished is correct, across restarts and with a scrape that is not atomic. Otherwise omitted. |

After a proxy restart all counters start from zero; the page starts a new window.

## Explanations
Each element has **What it is**, **What changing it does**, **What to watch**, shown on demand.
Each method also states its limit:

| Method | Limit to state |
|---|---|
| Round Robin | Ignores how busy or slow a worker is. |
| Weighted | All lab weights are 1, so it behaves like Round Robin here. |
| Least Requests | Counts open requests, not how expensive they are. |
| Least Time | Does not try a slow worker again by itself. |
| Decay | Tries an unused worker again after 10 s; can still pick a failing one while passive health is off. |
| P2C | Compares only two random workers each time. |
| HALB (Hybrid Adaptive Load Balancer) | Values not calibrated; no result shows it is better. |

The "not calibrated" label changes only when PB-24 is done and its configuration frozen.

## Controls
| Control | Effect | Mechanism |
|---|---|---|
| Traffic rate and mix (light, CPU, I/O, or 70/20/10 mixed) | Instant | Helper sends the requests. |
| Stop / start a worker | Instant | `docker compose stop` / `start`. |
| Not ready | Instant | `USR1` / `USR2` signal. |
| Slow, errors | Instant on/off | `ALRM` / `VTALRM` signal; needs the fault mode in the worker's settings. |
| Slow delay (1 to 5000 ms) or fault mode | Worker restart | One mode per worker at a time. |
| Capacity: full, half, quarter CPU | Worker restart | CPU limit; the worker reads it only at start. |
| Routing method (7) | Proxy restart | `POLICY`. |
| Passive health on/off | Proxy restart | Proxy settings. |

During a restart the page says what is happening and why replies pause.

## Constraints
- **Generated settings and Compose overrides go in `.labui/`** (git-ignored). Writing them under
  `config/` or `deploy/` would make measured runs invalid.
- Existing experiment validity rules are not weakened.
- `lrt-decay` needs `lrt_decay`; use `idle_ms` 10000 as in `config/pb51/proxy-decay.json`.
- Passive health uses the block in `config/pb50/proxy-f5-c2000.json`.
- HALB is labelled "not calibrated yet" until PB-24 freezes its values.
- All text is in plain English (OR-05).
- `node_modules` must not be seen by `gofmt -l .` or `go test ./...` (some npm packages ship Go files).
- Tests come with the code (OR-06): the helper's guards and command building at minimum.

## Lab ownership
Starting `make lab` during a measured run is an **experimental-isolation defect that exists today**
(owner, 2026-12-07). Nothing below is changed until PB-24 calibration has finished.

**Mechanism:** one exclusive `flock(2)` kernel lock on a per-user file, `~/.cloudadapt/lab.lock`, so
all checkouts share it. Every actor checks the lab's state **and** acts while holding it, which leaves
no gap between check and action. The kernel releases the lock when the holder dies, so there are no
stale locks to detect or delete. `flock` is not a command on macOS: a small Go subcommand takes the
lock and runs the given command under it (standard library only).

| Actor | Holds the lock | Checks while holding it |
|---|---|---|
| `make lab`, new `make lab-down` | for the `docker compose` command | nothing else holds the lab |
| Helper | its whole life | `make lab` services run, from this checkout |
| `pilot.sh` | the whole run | no monitoring containers (existing check) |
| `benchmark.sh`, `climb.sh`, `pb24.py` and other campaign drivers | the whole campaign | as their runs |
| `make test-integration` | the whole test | no monitoring containers |

- **Nesting:** a campaign passes its open lock to its runs; a run accepts it only if locking that
  descriptor succeeds on the same file. Programs that outlive their parent must not inherit it.
- **Helper without ownership:** it serves only a conflict screen with "Try again" and touches nothing.
- **Conflict:** acquiring never waits. It fails at once and names the holder (kind, process ID,
  checkout, start time). That text is for people only; it never decides ownership.
- **Release:** on exit, including Ctrl-C. The file stays; only the kernel lock matters.
- **Crash:** the lock frees itself. A crashed helper stops its traffic with it but can leave faults or
  reduced capacity; the next start says so and offers Reset. A crashed pilot keeps today's behaviour
  for its `results/raw/.pilot-lock`.
- **Lab left running:** the lock is free but monitoring is up, so measured runs refuse (existing).
- **Limits:** typing `docker compose` directly bypasses the lock; so do checkouts older than this
  change. The README must send people to `make lab-down`.
- **Timing:** this changes experiment tooling and so `git_commit`. It must land before the first
  evaluation run or after the last one (owner decides).

## Helper safety
- Binds `127.0.0.1` only. Strict `Host` check on every request; same-origin check on every request
  that changes anything.
- Accepts only named operations with allowlisted services (`proxy`, `worker1` to `worker3`) and
  validated values. Never a shell string, path, URL or Docker argument from the page.
- Operations that restart or reconfigure run one at a time; others wait or are refused.
- Traffic stops when the helper exits, including on Ctrl-C.
- Traffic goes only to the lab proxy.

## New dependencies (approving this design approves them; OR-02)
Node.js to build, and the npm packages `react`, `react-dom`, `vite`, `@vitejs/plugin-react`,
`typescript`, `@types/react`, `@types/react-dom`, with the packages they require. Versions are pinned by a committed lock file. No animation or UI library.
Any further package is asked for separately.

## Claude's calls (check these)
- Dots drawn with SVG.
- **Reset** asks for confirmation, then: stops traffic, removes all faults and "not ready", starts
  stopped workers, restores full capacity, and restarts the proxy with Round Robin and passive health
  off, from `config/proxy.compose.json`. It reports each step and any failure.
- Traffic is off when the page opens.
- The default fault mode is slow, 200 ms, as in `config/pb51/worker-slowdown200.json`; errors have no
  count limit. `make lab` workers have no fault mode, so the first use on a worker restarts it.
- Traffic is capped at 200 requests/s to start with; the cap is checked on the real lab and any
  change is brought back to the owner.
- Counts and states come from the proxy's `/metrics`; passive health events from the proxy log.
- Open requests per worker are worked out as routed minus finished (to be verified while building).
- The built page is not committed.
- One-click stories ("One weak worker") are a later enhancement, outside this version (owner).

## Left to the builder
Component layout, visual style, animation pacing, wording of explanations (owner reviews), helper
package structure.

## Process
1. Design revisions written (done).
2. Screens, including Reset confirmation, traffic off, worker states, missing data and ownership
   conflict (drawn).
3. Screens rendered to PNG and reviewed; owner approves.
4. Backlog item, requirements, acceptance criteria, test plan (risky tier). Dependency approval in
   the evidence log (OR-02).
5. Review of lab ownership and browser security.
6. Build.

No implementation, laboratory experiment, runtime configuration change or commit while the PB-24
calibration campaign runs.
