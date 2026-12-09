# Routing demo: honest live dots and an Algorithm Explorer (PB-58)

Status: **approved with revisions by the owner, 2026-12-08 (EV-222).** Risky tier.

## Why

The owner demos the lab to professors, students and engineers. A newcomer should switch method,
advance one routing decision at a time and see why different methods choose different workers.

Two faults in today's dots (read from the code, EV-223):
- `routed` is a count over a rolling 10 s window (`internal/labui/state.go`), and the page draws
  the change in that count. At a steady rate it hardly changes, so the dots do not follow new
  requests.
- Each branch is capped at 5 dots on its own, which hides an uneven split.

## Goals

- Dots follow newly observed assignments and keep their relative sizes.
- Every method can be stepped, with its inputs at decision time on screen.
- The pick is made by the real Go policy. No scoring formula is written twice.
- No existing code the proxy runs is changed.

Failure even if it works: an audience takes the Explorer for live traffic or for results.

## Non-goals

Live decision replay; passive health; HALB ablation switches; WRR weight editing; saving or
sharing scenarios; any evaluation use.

## Approaches

| Approach | Trade-off | Choice |
|---|---|---|
| Proportional dots | Small; explains nothing | Picked (part A) |
| Explorer on the real Go policies | Made-up state | Picked (part B) |
| Record and replay live picks | Changes the measured proxy path | Not picked |
| JavaScript copy of the policies | Could drift from Go | Rejected |

## A. Live dots

- The helper adds `new_routed` per worker: assignments since its previous reading of the same
  proxy process. It is null after a counter reset, a restart or an unreadable scrape.
- The page shares one budget of 15 dots. Total of 15 or fewer: exact counts. Above: largest
  remainder, and a worker with new requests gets at least one.
- No new assignments, no dots.
- Caption: dots are aggregated traffic, not single requests or their order.

## B. Algorithm Explorer

A second tab, "Algorithm Explorer", beside "Live Lab". It works when the lab is down or busy.
Three worker columns under a proxy node, as in the live topology; the chosen column is marked.

```
SYNTHETIC INPUTS · NOT EVALUATION RESULTS
[RR][SWRR][LR][LRT][LRT-Decay][P2C][HALB]   Scenario [..]   Request [light|cpu|io]
[Next request]  [Reset]
                 Worker 1       Worker 2       Worker 3
in flight        3              1  <- picked    2
controls         [Finish]       [Finish]        [Finish]
Why: Worker 2 has the fewest requests in flight.
History: 3 · light -> Worker 2 ...
```

- **Stateless replay.** The page sends method, scenario and the list of actions (at most 200).
  The helper builds a fresh sandbox, replays them and returns the view. Reset is an empty list;
  switching method replays the same actions, so methods are compared on equal input.
- Actions: next request; finish; fail (HALB); speed normal or slow (LRT, LRT-Decay, HALB); CPU low,
  high or no reading (HALB); worker out or back (all); advance clock 6 s (LRT-Decay, HALB).
- The explanation is a table with one column per worker, built in Go from the state read before
  the pick. History entries do not change afterwards.

| Method | Rows and notes |
|---|---|
| `rr` | Rotation position and next worker |
| `wrr` | Weight, score before, score after |
| `lr` | In flight; which worker wins a tie |
| `lrt` | Average for this class; in flight; average before and after on each finish |
| `lrt-decay` | As `lrt`, plus sample age and "expired, measured again" |
| `p2c` | The two sampled workers and their in-flight counts |
| `halb` | Sampled pair; for CPU, latency, active work and errors: raw, normalized, weight, points; total; fallback, slow start, omitted error term, degraded multiplier |

## Guided scenarios (synthetic)

| Scenario | Start state |
|---|---|
| Equal workers | Weights 1/1/1, CPU low, normal speed, no history |
| Unequal capacity | Weights 3/1/1; workers 2 and 3 CPU high |
| Busy worker | Worker 1 has 4 `cpu` requests in flight and CPU high |
| Slow worker recovers | Every worker has a sample per class; worker 2's was slow, its speed is now normal |
| Mixed pressure | Every worker has a sample per class; worker 2's are slow and so is its speed; worker 1 CPU high, others low; worker 3 has 4 `cpu` requests in flight; weights 1/1/1 |

## Synthetic values (made up for illustration, never calibration values)

Seed 1. Reference latency 2, 7, 25 ms and capacity 17 units (copied from the lab config); cost
units 1, 4, 2 and EWMA alpha 0.2 (router defaults); idle expiry 10 s (the lab page's `idle_ms`);
slow = 10 times reference; CPU low 20%, high 90%; error awareness on. The sandbox reads no
config file.

## No change to the router's existing code

A new file inside `internal/router` can reach the policies' state without editing them:
- Sampled pair: copy the sandbox generator's state, then call the real `admit` and `draw` on a
  shadow copy. The real policy's random sequence is untouched.
- HALB points: call the real `score` with only one weight set.

Checked in a scratch copy (EV-223): 10,000 shadow draws matched; four one-weight calls summed
to the total; every proxy symbol kept its size except the line table, and the router machine code
was the same. So there is no hot-path overhead to benchmark. Rejected: recording the pair inside
`draw` (would change measured code).

## Isolation and security

The endpoint `POST /api/sandbox` keeps the Host, Origin, content type and strict JSON checks,
limits the body to 16 KiB and the actions to 200, and touches no lab object: no Docker, traffic,
live registry, config file or results. It skips the busy and ownership refusals (AC-58 as amended).
