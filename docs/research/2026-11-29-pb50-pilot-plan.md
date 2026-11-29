# Pilot plan: passive health (PB-50 to PB-52)

**Status:** proposed, awaiting the owner's review (EV-59). Design: `docs/adr/ADR-11-passive-health.md`.
Values marked **unset** are not defined by any document and are not chosen here.

## 1. Stages

| Stage | Content | Policies | Item | Must finish before |
|---|---|---|---|---|
| 1 | Deterministic correctness and concurrency tests, fake clock | component and proxy | PB-48 | PB-20 |
| 2 | Candidate screening | `rr`, `lr`, `lrt` | PB-50 | stage 3 |
| 3 | Selection on independent pilot data | `rr`, `lr`, `lrt` | PB-50 | stage 4 |
| 4 | Generality check of the selected setting | all six | PB-52 (after PB-23) | PB-24 |
| 5 | Freeze configuration and hashes | — | PB-24 | evaluation |
| 6 | Formal evaluation and ablations | all | PB-25 to PB-29 | analysis |

## 2. Candidates [owner]

Consecutive failures 2, 3, 5 × cooldown 2, 5, 10 s = **9 settings**, compared with the mechanism off.
Probes in flight per backend 1; ejected backends at most 1; fixed cooldown.

## 3. Scenarios

The fault mode (PB-49) makes workload routes return 500 while `/healthz` and `/readyz` return 200,
switched by a signal. Which signal is open (OQ-51): SIGUSR1 and SIGUSR2 already switch the readiness
fault. The existing readiness fault is unchanged.

| ID | Injected on one backend unless stated | Measures | Unset |
|---|---|---|---|
| PF1 | Fails from the start | failed requests, time to ejection, probes and their failures | window length |
| PF2 | Healthy, fails, recovers | failed requests, time to ejection and to return, share after return | fault and recovery times |
| PF3 | Isolated errors | false ejections | **error pattern and rate** (see §5, issue 1) |
| PF4 | Slow, then fast again | share before and after | delay, timing |
| PF5 | All backends fail | pool never emptied by ejection; blocked and fail-open events | window |
| PF6 | No fault | ejections (must be 0), P95 and share against mechanism off | — |

PF4 needs a slowdown control on a worker; E06 needs the same, and no item provides it yet.

The fault start is placed at a random point of the probe cycle (EV-45), from the pilot seed.

## 4. Independence from evaluation data [owner]

Separate seeds, run IDs and configuration files; results under `results/pilot/`; no pilot run is
reused as evaluation data. The proxy restarts for every run. Policy and setting order are randomised
within blocks (NFR-05). Run length and validity follow NFR-01 and NFR-02, but PF5 cannot reach
NFR-02's 10,000 successful requests, and PF1 may not, depending on its window: **open** (OQ-50,
EV-62). Raw output and event files are kept.

## 5. Selection priorities [owner], and what they still need

Applied in this order:

1. Fewest failed requests in PF1 and PF2.
2. No false ejection in PF3.
3. At least one actively ready backend remains available under passive ejection.
4. No ejection in PF6.
5. P95 in no-fault paired runs at most 5% worse than with the mechanism off, **after** showing that
   5% exceeds normal run-to-run variation.
6. Recovery and bounded probation verified.
7. Prefer the simpler setting when results are comparable.

Issues to settle before any run:

1. **Isolated errors cannot separate the candidates.** Every candidate needs at least 2 consecutive
   failures, so single errors between successes never eject under any of them, and PF3 would always
   pass. To discriminate, PF3 needs a random error rate, so that consecutive errors sometimes occur;
   then "no false ejection" depends on that rate and the run length. Example: a backend that serves
   about 3,300 requests with 1% random errors is expected to see about 0.33 consecutive error pairs
   per run (arithmetic, not measured), so at threshold 2 a zero-ejection rule would fail in some runs.
   The rate must be fixed first.
2. Priority 1 favours a low threshold and a long cooldown (a failing backend costs about one failed
   probe per cooldown); PF2 recovery favours a short one. "Comparable" needs a margin, or priority 1
   alone decides the cooldown. A maximum acceptable return time is **unset**.
3. Priority 5: first run mechanism-off against mechanism-off to measure paired P95 variation. The
   number of such runs is **unset**.
4. Priority 3 is guaranteed by construction (fail-open); the pilot verifies it.
5. How stage 3 runs differ from stage 2 runs (seeds, repetitions) and which settings pass screening
   are **unset** (OQ-47).

## 6. Enhanced latency baseline: inclusion criterion [P]

Decided and recorded before PB-24, and not changed after evaluation data exists. Include the chosen
variant in formal evaluation only if all hold:

1. Its deterministic starvation test passes, and the `lrt` limitation tests are unchanged.
2. In PF4, after the slow backend recovers, the variant sends it requests again within a window **W**
   in every one of **n** runs, and `lrt` does not.
3. In PF6, its P95 is within the validated tolerance of `lrt`'s.

**W** and **n** are unset. If the criterion fails, the result is reported and the variant is left out.
PB-51 runs checks 2 and 3 and records the decision before PB-24 (AC-48). What the stage 4 check
(AC-49) requires to pass, what follows a failure, and whether an included variant joins it are
**unset** (OQ-47).

## 7. Run count and the load problem

Stage 2 with all six scenarios: (9 settings + off) × 3 policies × 6 scenarios = **180 runs per
repetition**, each with at least 10,000 successful requests (NFR-02; see OQ-50 for the fault runs).
Repetitions are unset, and stage 3 runs are not counted here.

- **Offered load is unset, and circular today:** sustainable capacity is calibrated in PB-24, which
  now comes after this pilot. Options: a short capacity measurement at the start of PB-50, or a fixed
  provisional rate chosen by the owner.
- A smaller screen is possible (for example PF1 to PF3 and PF6 first, 120 runs), then PF2, PF4 and
  PF5 for the survivors. This is a suggestion, not approved.

## 8. Ablation in formal evaluation [owner]

HALB error term on/off × passive ejection on/off (4 combinations), with the scenarios and run counts
set in PB-29. Open points: ADR-11 U-4.
