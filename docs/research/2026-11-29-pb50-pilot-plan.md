# Pilot plan: passive health (PB-54, PB-50 to PB-52)

**Status:** proposed. Owner decisions of EV-59 and EV-64 applied; final approval open (OQ-49).
Design: `docs/adr/ADR-11-passive-health.md`. Marks: **[O]** decided by the owner, **[P]** proposed.
Values marked **unset** are not defined by any document and are not chosen here; all are listed in
§12 and must be recorded before the first run that uses them.

## 1. Stages

| Stage | Content | Policies | Item | Must finish before |
|---|---|---|---|---|
| 0 | Preliminary load characterization | `rr` | PB-54 (after PB-16, PB-17, PB-53) | PB-50 |
| 1 | Deterministic correctness and concurrency tests, fake clock where possible | component and proxy | PB-53, PB-48, PB-49 | PB-50 |
| 2 | Candidate screening | `rr`, `lr`, `lrt` | PB-50 | stage 3 |
| 3 | Selection on separate pilot runs | `rr`, `lr`, `lrt` | PB-50 | stage 4 |
| 4 | Generality check of the selected setting | all six | PB-52 (after PB-23) | PB-24 |
| 5 | Freeze configuration and hashes | — | PB-24 | evaluation |
| 6 | Formal evaluation and ablations | all | PB-25 to PB-29 | analysis |

## 2. Candidates [O]

Consecutive failures 2, 3, 5 × cooldown 2, 5, 10 s = **9 settings**, compared with the mechanism off.
One probe in flight per backend; at most 1 ejected backend; fixed cooldown.

## 3. Preliminary load characterization (PB-54, AC-52)

Purpose [O]: a valid sustainable pilot load without the full PB-24 calibration.

- Pinned lab (PB-16), run records (PB-17), forwarding deadline in place (PB-53), passive health off,
  constant arrival rate in rising steps. [P]
- Sustainable [P]: the highest step whose run is valid (NFR-01) and at least 99% successful (the
  figure NFR-10 uses). Measured with three workers and with two (one stopped).
- The pilot rate is below the two-worker figure, so one ejection does not overload the rest. [P]
- Step sizes, step duration, margin below the figure and the request mix are **unset**.
- Data go under `results/pilot/` and are never evaluation data [O]. This replaces no part of PB-24.

## 4. Scenarios

Faults use the PB-49 workload fault (ADR-11 §14), on one backend unless stated. The fault start is
placed at a random point of the probe cycle (EV-45), from the pilot seed. Fault times come from the
worker's log lines.

| ID | Scenario | Profile | Measures | Unset |
|---|---|---|---|---|
| PF1 | Fails from the start | error | failed requests, time to ejection, probes and their results | window length |
| PF2 | Healthy, fails, recovers | error | failed requests, time to ejection and to return, share after return | fault and recovery times |
| PF3a | Isolated single failures (correctness check) [O] | error, count 1, activated repeatedly | ejections (must be 0) | activations, spacing |
| PF3b | Bursts of 2, 3 and 5 consecutive failures, then recovery [O] | error, count 2, 3 or 5 | ejections, failed requests, time excluded after the burst ended, observed failure runs | bursts per run, spacing |
| PF4 | Slow, then fast again (used by PB-51, §9) [P] | slowdown | share before and after | delay (below the deadline), timing |
| PF5 | All backends fail | error, all three | §5 | duration, rate |
| PF6 | No fault | none | ejections (must be 0), P95 and share against mechanism off | — |

Expectations to check, from arithmetic, not measured: if failures arrive consecutively, threshold
`t` ejects on a burst `N` only when `N ≥ t`. If only probes then reach the backend, `N − t` probes
fail and return takes `N − t + 1` cooldowns; requests already in flight also consume the burst.
Concurrency can break up a burst (ADR-11 L-6), so the `streak_reset` events are recorded.

PF5 expectation: with a cap of 1 and all three ready, one backend is ejected, further ejections are
recorded as blocked, and **no fail-open occurs**. Fail-open is covered by deterministic tests
(AC-43).

## 5. Run rule for the all-failing scenario [O]

An exception to NFR-02, for deliberately all-failing runs only (PF5):

- Fixed observation duration and offered request rate instead of 10,000 successful requests.
- Record scheduled and completed iterations, failures, dropped iterations, ejections, probe results,
  fail-open events and time in each state.
- Success-only metrics are reported as **unavailable**, not zero.
- Load-generator validity (NFR-01) applies as usual.

PF1 and PF2 are not covered: they keep serving from healthy backends and must meet NFR-02.

## 6. Independence from evaluation data [O]

Separate seeds, run IDs and configuration files; results under `results/pilot/`; no pilot run,
including stage 0, is reused as evaluation data. The proxy restarts for every run. Policy and
setting order are randomised within blocks (NFR-05). Run length and validity follow NFR-01 and
NFR-02, except §5. Raw output and event files are kept.

## 7. Selection and rejection criteria, fixed before any run

The owner's priorities (EV-59), in their order: (1) fewest failed requests in PF1 and PF2; (2) no
false ejection; (3) at least one ready backend stays available; (4) no ejection in PF6; (5) no-fault
P95 at most 5% worse than mechanism-off, once 5% is shown to exceed normal variation; (6) recovery
and bounded probation verified; (7) prefer the simpler setting when comparable.

**Proposed form [P]. This changes the order: priorities 2 to 6 become rejection tests applied before
priority 1 ranks the survivors.**

Reject a setting if, under any of the three policies:

| ID | Rejection test | From priority |
|---|---|---|
| X-1 | Any ejection in PF6 | 4 |
| X-2 | Any ejection in PF3a | 2 |
| X-3 | Any 503 while a backend was actively ready | 3 |
| X-4 | PF6 paired P95 more than 5% worse than mechanism-off | 5 |
| X-5 | More than one probe in flight for a backend, or a backend that stopped failing in PF2 or PF3b still ejected at run end | 6 |

Rank the survivors:

| ID | Rank by | From |
|---|---|---|
| K-1 | Fewest failed requests in PF1 and PF2: sum over the three policies of the median per policy | priority 1 |
| K-2 | If comparable: least time excluded after a burst ended, PF3b | new |
| K-3 | If still comparable: higher threshold, then shorter cooldown | priority 7, "simpler" |

- **Comparable:** two settings' medians differ by no more than the larger of their own spreads
  (largest minus smallest across repetitions). This needs at least 2 repetitions.
- X-4 needs mechanism-off against mechanism-off (A/A) runs first. If their paired P95 differs by 5%
  or more, X-4 cannot be applied: stop and ask the owner.
- Screening passes to selection every setting not rejected by X-1, X-2, X-3 or X-5. Selection uses
  new runs and seeds on the same scenarios and applies every test.
- If every setting is rejected, report it and ask. No criterion changes after data is seen.

## 8. Generality check (PB-52)

The selected setting runs on all six policies, which come from PB-23 [O]. HALB uses provisional
values (ADR-11 L-7). The pass criterion, the action on failure, and whether an included latency
variant joins are **unset**.

## 9. Enhanced latency baseline: inclusion check (PB-51)

Recorded **before the freeze and before any formal result is examined** [O]: the criterion below,
the exploration parameters and the evaluation budget. Not changed afterwards. Include the chosen
variant in formal evaluation only if all hold [P]:

1. Its deterministic starvation test passes, and the `lrt` limitation tests are unchanged.
2. In PF4, after the slow backend recovers, the variant sends it requests again within a window **W**
   in every one of **n** runs, and `lrt` does not.
3. In PF6, its P95 is within the validated tolerance of `lrt`'s.

**W**, **n**, the tolerance, the interval and the budget are **unset**. PB-51 runs checks 2 and 3
and records the decision before PB-24 (AC-48). If the criterion fails, the result is reported and
the variant is left out. The variant's tuning budget counts under NFR-04.

## 10. Run count

Stage 2: (9 settings + off) × 3 policies × 8 runs (PF1, PF2, PF3a, three PF3b sizes, PF5, PF6) =
**240 runs per repetition**, up from 180 in the previous version. All but the 30 PF5 runs need at
least 10,000 successful requests. Stage 3, A/A, stage 0 and PF4 runs come on top. A smaller screen
is possible but not approved.

## 11. Ablation in formal evaluation [O]

HALB error awareness on/off × passive ejection on/off (4 combinations), with the scenarios and run
counts set in PB-29. Definition of "off": ADR-11 §9.

## 12. Unset values (OQ-47, OQ-48)

| Needed by | Values |
|---|---|
| PB-54 | rate steps, step duration, margin below the two-worker figure, request mix |
| PB-50 | warm-up within NFR-02's 30–60 s, request mix, repetitions, number of A/A runs, PF1 window, PF2 fault and recovery times, PF3a activations and spacing, PF3b bursts and spacing, PF5 duration and rate |
| PB-51 | PF4 delay and timing, exploration interval, W, n, P95 tolerance, evaluation budget |
| PB-52 | pass criterion, action on failure, whether the variant joins |
