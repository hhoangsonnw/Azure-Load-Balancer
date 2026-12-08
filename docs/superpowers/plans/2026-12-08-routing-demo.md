# Routing demo implementation plan (PB-58)

> Execution runs through the `cloudadapt-orchestrator` harness (Orca workers), risky tier.
> Each worker reads this plan and the design.

**Spec:** `docs/superpowers/specs/2026-12-08-routing-demo-design.md`
**Satisfies:** AC-61, AC-62, AC-63 (and amended AC-58); NFR-31, NFR-18.

## Global constraints
- No existing `.go` file under `internal/router` is modified; nothing changes under `cmd/proxy`,
  `cmd/worker`, `internal/health`, `internal/metrics`, `config/`, `deploy/`, `experiments/`, `results/`.
- Standard library only; `go.mod` and `ui/package.json` dependencies unchanged.
- New files in `internal/router` import only packages `cmd/proxy` already links, and have no
  `init()` and no package-level variable with an initializer.
- No test is deleted or loosened. `TestLabUIStateShape` gains the new field.
- All text in plain English.

## Part 1: Go (`internal/router/sandbox*.go`, `internal/labui/`)

Export one function: `router.Explore(policy, scenario string, actions []SandboxAction) (SandboxView, error)`.
Pure: no globals, no clock except a fixed virtual start, no file or network access.

- One fresh `Registry` and one real policy (`rr`, `wrr`, `lr`, `lrt`, `lrt-decay`, `p2c`, `halb`),
  constructed with the design's synthetic values and seed 1.
- Set `now` of `HALB` and `LRTDecay` to the virtual clock (and `HALB.intervalEnd` from it).
  For `p2c` and `halb`, replace the sampler generator with `rand.New(pcg)` where
  `pcg = rand.NewPCG(1, 1)`.
- `next`: read the state, build the explanation, then call the real `Pick` on the eligible set,
  then reserve as `proxy.go` does (`ReserveUnits` with cost units for `halb`, else `Reserve`).
- Shadow for sampled methods: a copy of the `PCG` state, and for HALB a copy of the policy's state
  fields (maps cloned; never copy a mutex). On the shadow call `admit`, `draw`, `errorEstimate`,
  `score`, `scoreCandidates`. If the shadow's choice differs from the real `Pick`, return an error.
- `finish` releases the oldest request on that worker and, like the proxy on a complete success,
  calls `Observe` (latency from the worker's speed) and `ObserveOutcome(success)` where the policy
  has them. `fail` releases and calls only `ObserveOutcome(backend failure)`. With nothing in
  flight both do nothing.
- Registry CPU readings use the real clock: call `SetCPU` immediately before each pick.
- Worker back for `halb` calls `StartSlowStart`.

### JSON contract (`POST /api/sandbox`)

Request, unknown or repeated keys refused:

```json
{"policy":"halb","scenario":"equal","actions":[
  {"type":"next","class":"cpu"},
  {"type":"finish","worker":"worker1"},
  {"type":"fail","worker":"worker1"},
  {"type":"speed","worker":"worker2","value":"slow"},
  {"type":"cpu","worker":"worker2","value":"none"},
  {"type":"member","worker":"worker3","value":"out"},
  {"type":"advance"}]}
```

`scenario`: `equal`, `unequal`, `busy`, `recovery`, `mixed`. `class`: `light`, `cpu`, `io`.
`speed`: `normal`, `slow`. `cpu`: `low`, `high`, `none`. `member`: `in`, `out`. A field that does
not belong to the type is refused. At most 200 actions, body at most 16 KiB.

Response 200:

```json
{"clock_s":6,
 "workers":[{"name":"worker1","weight":1,"in_flight":2,"units":5,"speed":"normal","cpu":"low","member":true}],
 "history":[
  {"step":1,"kind":"decision","class":"cpu","picked":"worker2","sampled":["worker2","worker1"],
   "summary":"Worker 2 has the lower score.",
   "rows":[{"label":"In flight","cells":["0","1",""]}],
   "notes":["Error term omitted: worker1 has no recent outcome."]},
  {"step":2,"kind":"update","class":"cpu","picked":"","sampled":[],
   "summary":"Worker 1 cpu average 7 ms -> 19.6 ms.","rows":[],"notes":[]}]}
```

`workers` and every `cells` have three entries in worker order. `kind` is `decision`, `update` or
`event`. `step` is the 1-based action index. `picked` is `""` when nothing was picked; then
`summary` says why. Arrays are never null. HTTP 400 for invalid input.

### Helper
- Route the path in `post` after the origin, content-type and request-target checks and before
  anything that reads `s.mu`, `s.gate`, ownership or busy. Its own 16 KiB limit.
- `workerState.NewRouted` (`new_routed`): `delta` between the last two scrapes in the tracker
  window; null with fewer than two, after a reset or restart.

## Part 2: page (`ui/`)
- Tabs "Live Lab" and "Algorithm Explorer" in the header, both reachable when the lab is
  unavailable. Arrow-key and screen-reader behaviour of a tab list.
- `routeSample` uses `current.workers[].new_routed` with a shared budget of 15 (design part A),
  keeps its existing refusals, and returns no dots when the reading did not advance.
- New caption: "Dots show aggregated traffic: how new assignments were split since the last
  reading. A dot is not one request, and the order is not shown."
- `ui/src/Explorer.tsx`: holds policy, scenario, class, actions; posts the whole list on each
  change; ignores a reply older than the latest request. One generic component renders `rows`.
  No policy logic in TypeScript. Controls shown per method as the design lists. Buttons disable at
  200 actions with a "Reset to continue" note. Selecting a history entry shows its table.
- Short "What it is" text per method and scenario, behind a disclosure. Topology first, little
  text, existing styles and tokens, restrained motion, none with reduced motion.
- Permanent label: "Synthetic inputs. Not live traffic and not evaluation results."
- `ui/src/lab.test.mjs` covers the dot allocation and the explorer's action list.

## Must be proven (QA, adversarial, review)
1. For all seven methods and long random action lists, the explorer's picks equal those of the same
   real policy driven directly with the same calls and seed. Same input twice gives equal output.
2. The explanation uses decision-time values: before reservation, finish or EWMA update; earlier
   history entries never change when actions are added.
3. HALB: points sum to the total (times the degraded multiplier when on); the picked worker has the
   lower total; fallback, slow start, omitted error term, degraded mode and one-worker cases are
   each shown correctly.
4. Ties, LRT unsampled workers, LRT-Decay expiry exactly at and beyond 10 s, all workers out.
5. Invalid input: unknown values, extra keys, repeated keys, wrong types, 201 actions, oversized
   body, foreign Host or Origin, wrong method or content type: refused, no side effect.
6. A sandbox request makes no Docker call, reads no config file, changes no lab state, and answers
   while the lab is busy, unowned or shutting down is safe.
7. Dots: exact at 15 or fewer, proportional above, none with no new assignments, none after a
   counter reset, restart, unreadable metrics or a stale reading.
8. The proxy is unchanged: no modified existing router file; `go tool nm` on a proxy built from the
   branch lists no sandbox symbol, and symbol sizes match `main` apart from the line table.

## Commands
`gofmt -l .` · `go vet ./...` · `go test ./...` · `go test -race ./internal/router/... ./internal/labui/...` ·
`npm --prefix ui ci && npm --prefix ui test && npm --prefix ui run build` · `make check`

## Visual check (coordinator, after merge)
Screenshots of: live tab with an uneven split; each of the seven methods after a decision; HALB with
fallback; an LRT-Decay expiry; a narrow window; reduced motion.
