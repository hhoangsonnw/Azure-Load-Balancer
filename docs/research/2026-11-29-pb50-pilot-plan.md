# Pilot plan: passive health (PB-54, PB-50 to PB-52)

**Status:** proposed. Owner decisions of EV-59, EV-64 and EV-67 applied; final approval open
(OQ-49). Design: `docs/adr/ADR-11-passive-health.md`. Marks: **[O]** owner decision, **[P]**
engineering proposal, **[D]** deferred. **Every [P] value or rule must be approved (OQ-47) before
PB-50, and those of §3 before PB-54.** Nothing here is chosen from data, and nothing changes after
data are seen. [O]

## 1. Stages

| Stage | Content | Policies | Item | Must finish before |
|---|---|---|---|---|
| 0 | Preliminary load characterization | `rr` | PB-54 (after PB-16, PB-17, PB-53) | PB-50 |
| 1 | Deterministic correctness and concurrency tests | component and proxy | PB-53, PB-48, PB-49 | PB-50 |
| 2 | Candidate screening | `rr`, `lr`, `lrt` | PB-50 | stage 3 |
| 3 | Selection on separate pilot runs | `rr`, `lr`, `lrt` | PB-50 | PB-51, PB-52 |
| — | Latency variant and its inclusion check | variant, `lrt` | PB-51 | PB-52 |
| 4 | Integrated system and generality check | all six, and the variant if included | PB-52 (after PB-23, PB-50, PB-51) | PB-24 |
| 5 | Freeze configuration and hashes | — | PB-24 | evaluation |
| 6 | Formal evaluation and ablations | all | PB-25 to PB-29 | analysis |

## 2. Candidates [O]

Consecutive failures 2, 3, 5 × cooldown 2, 5, 10 s = **9 settings**, compared with the mechanism off.
One designated recovery request per backend; at most 1 ejected backend; fixed cooldown.

## 3. Preliminary load characterization (PB-54, AC-52)

Purpose [O]: a valid sustainable pilot load without the full PB-24 calibration. Its data stay under
`results/pilot/`, are never evaluation data, and replace no part of PB-24. [O]

| Item | Proposal [P] |
|---|---|
| Setup | Pinned lab (PB-16), run records (PB-17), forwarding deadline (PB-53), passive health off |
| Request mix | `GET /light` only, so completions overlap as little as possible |
| Steps | Constant arrival rate from 100 requests/s in steps of 100, each 30 s warm-up then 60 s |
| Sustainable | Highest step whose run is valid (NFR-01) and at least 99% successful (NFR-10's figure); stop at the first step that fails either |
| Cases | Three workers, and two (one stopped) |
| Pilot rate | 50% of the two-worker figure (E01 uses about 50% of capacity), so one ejection does not overload |

## 4. Scenarios

Common [P]: offered rate = pilot rate; warm-up 30 s, excluded; observation **D** = the larger of
60 s and 10,500 ÷ pilot rate seconds, rounded up to 10 s, the same for every scenario and setting.
Times below count from the start of observation. `o` is an offset drawn uniformly from 0 to 2 s (one
readiness probe interval, EV-45) from the run's seed.

| ID | Fault on one worker unless stated | Profile | Fault timing [P] | Measures |
|---|---|---|---|---|
| PF1 | Fails from the start | error | active before the first request, whole run | failed requests, probes and their results |
| PF2 | Healthy, fails, recovers | error | on at 5 s + `o`, off 30 s later | failed requests, time to ejection and to return, excluded time |
| PF3a | Isolated single failures (correctness check) [O] | error, count 1 | 10 activations, every 5 s from 5 s + `o`, each switched off after 1 s | ejections (must be 0) |
| PF3b | Bursts of **2, 3 and 5** consecutive failures, then recovery [O] | error, count N | two bursts, on at 5 s + `o` and 30 s + `o`, each switched off after 1 s | ejections, failed requests, excluded time |
| PF4 | Slow, then fast again (PB-51 only) | slowdown | [D] (OQ-48) | share before and after |
| PF5 | All workers fail | error, all three | active before the first request, whole run | §5 |
| PF6 | No fault | none | — | ejections (must be 0), P95 and share against mechanism off |

**Bursts, reproducibly [P] (needs the count mechanism of OQ-51).** After activation the worker fails
the next N workload requests it receives, in arrival order, then serves normally. The tooling sends
deactivation 1 s after activation, so the worker is repaired at the same moment under every setting,
whatever that setting routed to it. No probe can fall inside the 1 s, because every cooldown is at
least 2 s. A seed is valid for size N only if its **mechanism-off** run failed N requests in both
bursts; this check does not depend on any candidate.

**Consecutive under concurrency [P].** Consecutive means the order in which the proxy applies
outcomes (ADR-11 §6). Requests already in flight can interleave successes, so every run records each
failure-run length (`streak_reset`, `ejected`). Every burst of a valid run is scored; none is
dropped after seeing what it did.

Expectations to check, arithmetic only: threshold `t` ejects on a burst `N` only when `N ≥ t`; a
setting that ejected then returns at its first probe, one cooldown after ejection.

PF5 expectation: with a cap of 1 and all three ready, one backend is ejected, further ejections are
recorded as blocked, and no fail-open occurs. Fail-open is covered by deterministic tests (AC-43).

PF4 delay [O]: below the response-header timeout and the forwarding deadline, with room for normal
workload time; margin proposed in ADR-11 §14.

## 5. Run rules that replace NFR-02's request target [O]

- **PF1 and PF2, every setting including mechanism off, and every policy including plain `lrt`:**
  fixed observation duration and offered rate. Compared runs share duration, rate, fault timing and
  paired seeds. No run is dropped for missing the success target: its failures are the evidence.
- **PF5:** fixed duration and rate. Record scheduled and completed iterations, failures, dropped
  iterations, ejections, probe results, fail-open events and time in each state (NFR-02).
- Success-only metrics with no successful request are `unavailable`, never zero (AC-17).
- Load-generator validity (NFR-01) applies as usual.

PF3a, PF3b and PF6 keep NFR-02; D is long enough for 10,000 successes at the pilot rate.

## 6. Independence and pairing

Separate seeds, run IDs and configuration files; results under `results/pilot/`; no pilot run is
reused as evaluation data. [O] The proxy restarts for every run. Policy and setting order are
randomised within blocks (NFR-05). A block is one scenario, policy and seed; every setting in it
uses the same seed for requests and fault times. Raw output and event files are kept.

Proposed [P]: screening uses 1 repetition (seed 101); selection uses 5 (seeds 201 to 205); A/A adds
one more mechanism-off PF6 run per policy and selection seed. An invalid run is repeated once with
the same seed; if invalid again, stop and ask. Invalid runs are kept and labelled.

## 7. Selection rule

### 7.1 Objectives

Definitions [O]; the averaging details are [P].

- **F** = mean failure fraction across persistent-failure scenarios. Per run,
  1 − successful ÷ attempted in the observation window. F is the mean over `rr`, `lr`, `lrt` and over
  PF1 and PF2. PF5 is left out: every request fails whatever the setting.
- **R** = mean fraction of the post-recovery observation window during which an actively ready,
  repaired backend remains passively excluded. Window: 20 s from the moment of deactivation (twice
  the longest cooldown). Excluded: OPEN or HALF-OPEN while ready, from the event file. R is the mean
  over `rr`, `lr`, `lrt` and, with equal weight, over **PF2 and the three burst sizes**; the two
  bursts of a run are averaged first. Bursts are therefore three quarters of R.

### 7.2 Correctness screen

Reject a setting if, under any policy:

| ID | Rejection test | From the EV-59 priority |
|---|---|---|
| X-1 | Any ejection in PF6 | 4 |
| X-2 | Any ejection in PF3a | 2 |
| X-3 | In any run: more than 1 ejected backend, or more than one designated probe in flight for a backend | 6 |
| X-4 | A repaired backend not CLOSED when its recovery window ends | 6 |
| X-5 | Selection only: median paired PF6 P95 more than 5% above mechanism off. Applied only if every A/A pair differs by less than 5%; otherwise stop and ask | 5 |

Priority 3 (a ready backend always remains available) holds by construction and is verified by the
deterministic tests (AC-43), not by a pilot test. [P]

### 7.3 Ranking, ties and spread [P]

1. Over the settings that pass, compute F and R (a setting's value is the median over repetitions).
   Remove every **Pareto-dominated** setting: A dominates B if A is no worse on both and strictly
   better on one.
2. Score **J = w × F/δF + (1 − w) × R/δR**, with minimum meaningful differences **δF = 0.001** (one
   request in a thousand) and **δR = 0.05** (1 s of the window), and **w = 0.5**. Equal weighting is an
   initial proposal, not a permanent decision. [O]
3. **Screening cut:** at most **4** undominated settings advance, those with the lowest J; equal J is
   broken by step 5.
4. **Selection** repeats 7.2 and step 1 on selection runs only. For each repetition k compute J(k);
   a setting's J is the median. The best setting has the lowest median J (equal medians: step 5).
5. A setting is **tied with the best** if the median of its paired differences J(k) − J_best(k) is
   below 0.5 (less than one meaningful difference in one objective), or if it is at least as good in
   2 or more of the 5 paired repetitions. Each setting is compared with the best only. **Tie-break:**
   higher threshold, then shorter cooldown ("simpler", priority 7).
6. Report every setting's F, R, J, spread (smallest and largest) and rejections, whatever the choice.
   If no setting passes, report it and ask.

**Why J divides by δ (arithmetic, not measured).** A setting that ejects on a burst excludes the
repaired backend for about one cooldown less 1 s, so R differs between settings by roughly 0.05 to
0.45. Probe failures are a small share of all requests: at 250 requests/s over 60 s, one failed probe
per cooldown is 0.002 at 2 s and 0.0004 at 10 s. Adding raw F and R with equal weights would let R
decide almost alone.

## 8. Integrated system and generality check (PB-52, AC-49, AC-55)

The selected setting runs on all six policies, and on the latency variant if PB-51 included it [O].
Pass [P]: each runs PF1, PF2, PF3a, the three PF3b sizes and PF6 once; for every one, X-1 to X-4 do
not fire and the integration criteria of AC-55 hold. On a failure, report, freeze nothing and ask. HALB uses provisional values (ADR-11 L-7).

## 9. Enhanced latency baseline: inclusion check (PB-51)

Recorded **before any formal result is examined** [O]: the criterion, exploration parameters and
evaluation budget. Not changed afterwards. Evaluated with the EWMA factor 0.2, without waiting for
PB-24. [O] Include the chosen variant only if all hold [P]:

1. Its deterministic starvation test passes, and the `lrt` limitation tests are unchanged.
2. In PF4, in every one of **n** runs, the variant's share of requests to the recovered backend
   within window **W** after recovery is at least **s**, and `lrt`'s share is below **s**.
3. In PF6, its P95 is within tolerance **T** of `lrt`'s.

**n, W, s, T**, the interval, the budget and the PF4 values are [D] (OQ-48). PB-51 records the
decision before PB-52. If it fails, the result is reported and the variant is left out. If it passes,
the variant runs the formal scenarios plain `lrt` runs, beside it. [O] Its tuning budget counts under
NFR-04.

## 10. Run budget (arithmetic from the proposals)

| Part | Runs |
|---|---|
| Screening: 10 settings × 3 policies × 7 scenario runs (PF1, PF2, PF3a, three PF3b, PF6) × 1 | 210 |
| Selection: up to 4 settings and off × 3 policies × 8 scenario runs (the 7 and PF5) × 5 | up to 600 |
| A/A: 3 policies × 5 seeds | 15 |
| **Total for PB-50** | **up to 825** |

At D = 60 s a run is 90 s plus restart; with an assumed, unmeasured 15 s restart that is about 24 h
of unattended machine time. Three selection repetitions instead of five would give up to 585 runs;
the consistency count in 7.3 would then have to be restated before approval. PB-54, PB-51 and PB-52
runs come on top.

## 11. Formal evaluation [O]

Primary configuration: passive health on, identical settings for every applicable policy. Every E05
run records ejection, probe, recovery and fail-open events, including runs with none. If passive
ejection affects E05 (proposed test [P]: any ejection in a primary E05 run), matched runs with it off
are made for HALB and Least Requests; the primary results are kept and their interpretation
qualified. Ablation: HALB error awareness on/off × passive ejection on/off, scenarios and run counts
set in PB-29.

## 12. Approval list

| Needed by | Item | State |
|---|---|---|
| PB-54 | §3 table: mix, steps, sustainable rule, two-worker margin | [P] |
| PB-49 | burst count mechanism; signal pair; delay and count bounds | [D] OQ-51, OQ-14 |
| PB-50 | offered load, warm-up 30 s, duration D, fault timings (§4), repetitions and seeds, invalid-run rule (§6) | [P] |
| PB-50 | F and R averaging and 20 s window, X-1 to X-5, J, δF, δR, w, screening cut, spread and tie rules (§7) | [P] |
| PB-51 | interval, n, W, s, T, evaluation budget, PF4 delay and timing | [D] OQ-48 |
| PB-52 | pass rule and action on failure (§8) | [P] |
