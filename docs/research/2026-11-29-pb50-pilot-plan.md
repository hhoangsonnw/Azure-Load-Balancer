# Pilot plan: passive health (PB-54, PB-50 to PB-52)

**Status:** §3 approved (EV-149); the §4 to §8 values and rules approved (EV-154), with the additions in §4 and the
changed X-5 in §7.2; PB-51 values stay deferred (OQ-48). Owner decisions of EV-59, EV-64, EV-67 and EV-70 applied.
Approval was asked under OQ-47 (the design was approved with OQ-49, EV-77). Design: `docs/adr/ADR-11-passive-health.md`. Marks: **[O]** owner decision, **[P]**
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
| Steps | Constant arrival rate from 100 requests/s in steps of 100, each 30 s warm-up, then the larger of 60 s and 10,500 ÷ rate seconds, rounded up to 10 s (NFR-02) |
| Sustainable | Highest step whose run is valid (NFR-01), has at least 10,000 successful requests (NFR-02) and is at least 99% successful (NFR-10's figure). The first step that fails any of these ends the climb, is labelled with what it misses, and is used for nothing else |
| Cases | Three workers, and two (one stopped) |
| Pilot rate | 50% of the two-worker figure (E01 uses about 50% of capacity), so one ejection does not overload |

## 4. Scenarios

Common [P]: offered rate = pilot rate; warm-up 30 s, excluded; observation **D** = the larger of
**70 s** and 10,500 ÷ pilot rate seconds, rounded up to 10 s, the same for every scenario and
setting. Times below are requested times from the start of observation. Two amounts are drawn from
the run's seed and so are shared by all paired runs: `o`, uniform from 0 to 2 s (one readiness probe
interval, EV-45), and `u`, uniform from 0 to 10 s (the longest cooldown). The faulted worker is
`worker1` unless stated. The seeded variation of PF2's fault length, shared by paired runs, and the
70 s minimum are owner decisions [O]; the ranges of `o` and `u` and the rest of the formula are [P].

| ID | Scenario | Policies | Profile | Fault timing [P] | Measures |
|---|---|---|---|---|---|
| PF1 | Fails from the start | `rr`, `lr`, `lrt` | error | active before the first request, whole run | failed requests, probes and their results |
| PF2 | Healthy, fails, recovers | `rr`, `lr`, `lrt` | error | on at 5 s + `o`, off 30 s + `u` later | failed requests, time to ejection and to return, excluded time |
| PF3a | Isolated single failures (correctness check) [O] | `rr`, `lr` [O] | error, count 1 | 10 activations, every 5 s from 5 s + `o`, each switched off after 1 s | ejections (must be 0) |
| PF3b | Bursts of **2, 3 and 5** consecutive failures, then recovery [O] | `rr`, `lr` [O] | error, count N | two bursts, on at 5 s + `o` and 30 s + `o`, each switched off after 1 s | ejections, failed requests, excluded time |
| PF4 | Slow, then fast again (PB-51 only) | variant, `lrt` | slowdown | [D] (OQ-48) | share before and after |
| PF5 | All workers fail | `rr`, `lr`, `lrt` | error, all three | active before the first request, whole run | §5 |
| PF6 | No fault | `rr`, `lr`, `lrt` | none | — | ejections (must be 0), P95 and share against mechanism off |

Plain `lrt` stays in PF1, PF2 and PF6; it takes no part in PF3a or PF3b. [O] Keeping it in PF5 is
proposed. [P]

**The window fits.** With `o` = 2 s and `u` = 10 s PF2 switches off at 47 s and its 20 s recovery
window ends at 67 s, inside the 70 s minimum. The random `u` keeps the repair from falling at a fixed
point of any cooldown. PF3b windows end by 28 s and 53 s; PF3a's last switch-off is by 53 s.

**Bursts, reproducibly [P] (needs the count mechanism of OQ-51).** After activation the worker fails
the next N workload requests it receives, in arrival order, then serves normally, which it logs. The
tooling requests deactivation 1 s after activation under every setting. A used-up burst may leave the
worker healthy before that; no probe falls in between, because every cooldown is at least 2 s.

**Timing record [O].** Each run records the requested and the observed (worker-logged) activation and
deactivation times, their differences and the achieved failure counts. A recovery window starts at
the observed deactivation, `fault_cleared`, never at the moment a burst was used up. Requested times
come from the tooling's clock and observed times from the worker's, so their difference includes any
offset between the two.

**Exposure [O: record it, and never treat a burst with too little traffic as a successful test; rule
P].** The worker records the requests it received and failed in each activation. A PF3a or PF3b
instance is **exposed** if the worker failed all N requests, or the setting ejected that backend
during the instance after at least its threshold of them had failed. A PF1, PF2 or PF5 activation is
exposed if the faulted worker received at least one request while it was active. Otherwise the
instance is insufficient: neither a pass nor a score. If any run of a scenario, policy and seed has
an insufficient instance, all settings of that scenario, policy and seed are repeated once, keeping
them paired; if it happens again, stop and ask. A setting already rejected needs no further
exposure. Every faulted run ends with the fault switched off, after the observation ends where the
scenario has no earlier switch-off, so that every activation has its counts.

**Exception, PF2 under `lrt` (EV-157).** `lrt` can send the faulted worker no request (EV-156). If any setting's
`lrt` run of a seed is insufficient, that whole (PF2, `lrt`, seed) group is left out of F and R for every setting,
with no repeat and no stop. F and R then average the remaining PF2 runs. The rejection tests still apply to these
runs. `rr` and `lr` keep the rule above.
**Exception, PF5 under `lrt` (EV-162).** With every worker failing, `lrt` can send one worker no request. A
(PF5, `lrt`, seed) group with an insufficient run is recorded and left out of the exposure rule, with no repeat and
no stop. PF5 is in neither F nor R. The rejection tests still apply to all of its runs. The first run of each
setting is the run of record; repeats already made are kept and are still tested for rejections. `rr` and `lr` keep
the rule above.
**Exception, PF1 under `lrt` (EV-164).** PF1 follows the PF2 rule above: if any setting's `lrt` run of a seed is
insufficient, that whole (PF1, `lrt`, seed) group is left out of F for every setting, with no repeat and no stop. F
then averages the remaining PF1 and PF2 runs. The rejection tests still apply to all of its runs, including repeats
already made.

**Consecutive under concurrency [P].** Consecutive means the order in which the proxy applies
outcomes (ADR-11 §6). Requests already in flight can interleave successes, so every run with the
mechanism on records each failure-run length (`streak_reset`, `ejected`). Every exposed burst of a
valid run is scored; none is dropped after seeing what it did.

Expectations to check, arithmetic only: threshold `t` ejects on a burst `N` only when `N ≥ t`; a
setting that ejected then returns at its first probe, one cooldown after ejection.

PF5 expectation: with a cap of 1 and all three ready, one backend is ejected, further ejections are
recorded as blocked, and no fail-open occurs. Fail-open is covered by deterministic tests (AC-43).

PF4 delay [O]: below the response-header timeout and the forwarding deadline, with room for normal
workload time; margin proposed in ADR-11 §14.

Added at approval (EV-154): request mix `GET /light` only; 50 virtual users; a start needs AC power and a 1-minute
host load below 6. No limit on a late fault signal: `difference_ms` is reported and invalidates nothing (OQ-107).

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
reused as evaluation data. [O] The proxy restarts for every run. A block is one scenario and seed;
policy and setting order are randomised within it (NFR-05), and every run in it uses the same seed
for requests and fault times. Raw output and event files are kept.

Proposed [P]: screening uses 1 repetition (seed 101); selection uses 5 (seeds 201 to 205); A/A adds
one more mechanism-off PF6 run per policy and selection seed. An invalid run is repeated once with
the same seed; if invalid again, stop and ask. Invalid runs are kept and labelled. With one
screening repetition PF2's recovery value reflects a single `u` (ADR-11 L-11).

## 7. Selection rule

### 7.1 Objectives [P]

The owner offered F and R for consideration; their definitions and averaging are proposals.

- **F** = mean failure fraction across persistent-failure scenarios. Per run,
  1 − successful ÷ attempted in the observation window. F is the mean over PF1 and PF2 and over
  `rr`, `lr`, `lrt`. PF5 is left out: every request fails whatever the setting.
- **R** = mean fraction of the post-recovery observation window during which an actively ready,
  repaired backend remains passively excluded. Window: 20 s from `fault_cleared` (twice the longest
  cooldown). Excluded: OPEN or HALF-OPEN while ready, from the event file. R is the mean, with equal
  weight, over **PF2 and the three burst sizes**. Each is first averaged over its policies (PF2: `rr`,
  `lr`, `lrt`; bursts: `rr`, `lr`) and, for bursts, over the two instances of a run. Bursts are
  therefore three quarters of R.

### 7.2 Correctness screen [P]

Reject a setting if:

| ID | Rejection test | From the EV-59 priority |
|---|---|---|
| X-1 | Any ejection in a PF6 run | 4 |
| X-2 | Any ejection in an exposed PF3a instance | 2 |
| X-3 | In any run: more than 1 ejected backend, or more than one designated probe in flight for a backend | 6 |
| X-4 | A repaired backend in PF2 or PF3b not CLOSED when its recovery window ends | 6 |
| X-5 | Selection only (per-seed reading: EV-155): median paired PF6 P95 above mechanism off by more than the larger of 5% and 0.1 ms, for any policy. Applied only if every A/A pair differs by less than that same amount; otherwise stop and ask (changed at approval, EV-154) | 5 |

Priority 3 (a ready backend always remains available) holds by construction and is verified by the
deterministic tests (AC-43), not by a pilot test.

### 7.3 Ranking, ties and spread [P]

Required by the owner: an inconsistent result must not let a substantially worse setting win. [O]

1. Over the settings that pass, compute F and R (a setting's value is the median over repetitions).
   Remove every **Pareto-dominated** setting: A dominates B if A is no worse on both and strictly
   better on one. Only the remaining settings take part below.
2. Score **J = w × F/δF + (1 − w) × R/δR**, with minimum meaningful differences **δF = 0.001** (one
   request in a thousand) and **δR = 0.05** (1 s of the window), and **w = 0.5**, which the owner calls
   an initial proposal and not a permanent decision.
3. **Screening cut:** at most **4** settings advance, those with the lowest J; equal J is broken by the
   tie-break order of step 5.
4. **Selection** repeats 7.2 and step 1 on selection runs only. For each repetition k compute J(k).
   The **best** setting has the lowest median J (equal medians: tie-break order).
5. A setting is **tied with the best** only if J(k) − J_best(k) is below 0.5 (less than one meaningful
   difference in one objective) in **every** repetition. The choice is the first, in tie-break order,
   among the best and its ties: **higher threshold, then shorter cooldown** ("simpler", priority 7).
6. **Inconsistent result:** if a setting that is not tied has J(k) below J_best(k) in 2 or more
   repetitions, choose nothing, report and ask.
7. Report every setting's F, R, J, spread (smallest and largest) and rejections, whatever the result.
   If no setting passes, report it and ask.

By steps 5 and 6 the chosen setting is never a meaningful difference or more worse than the best in
any repetition.

**Why J divides by δ (arithmetic, not measured).** A setting that ejects on a burst excludes the
repaired backend for about one cooldown less 1 s, so R differs between settings by roughly 0.05 to
0.45. Probe failures are a small share of all requests: at 250 requests/s over 70 s, one failed probe
per cooldown is 0.002 at 2 s and 0.0004 at 10 s. Adding raw F and R with equal weights would let R
decide almost alone.

## 8. Integrated system and generality check (PB-52, AC-49, AC-55)

The selected setting runs on all six policies, and on the latency variant if PB-51 included it [O].
Pass [P]: each runs PF1, PF2 and PF6 once, and every one except plain `lrt` also runs PF3a and the
three PF3b sizes (exposure rule of §4); X-1 to X-4 do not fire and the integration criteria of AC-55
hold. Leaving plain `lrt` out of PF3 here follows the owner's statement that it remains in PF1, PF2
and PF6, which was given for parameter selection; it is put to the owner with this rule. On a
failure, report, freeze nothing and ask. HALB uses provisional values (ADR-11 L-7). Whether the pass
rule is acceptable is part of OQ-47.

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
| Screening: 10 settings × (PF1, PF2, PF6 on 3 policies, and PF3a and three PF3b on 2) × 1 = 10 × 17 | 170 |
| Selection: up to 4 settings and off × (PF1, PF2, PF5, PF6 on 3 policies, and the four PF3 runs on 2) × 5 = 5 × 20 × 5 | up to 500 |
| A/A: 3 policies × 5 seeds | 15 |
| **Total for PB-50** | **up to 685** |

At D = 70 s a run is 100 s plus restart; with an assumed, unmeasured 15 s restart that is about 22 h
of unattended machine time. Three selection repetitions instead of five give up to 479 runs, about
15 h; the count in 7.3 step 6 would then have to be restated before approval. Repeated blocks,
PB-54, PB-51 and PB-52 runs come on top.

## 11. Formal evaluation [O]

Primary configuration: passive health on, identical settings for every applicable policy. Every E05
run records ejection, probe, recovery and fail-open events, including runs with none. If passive
ejection affects E05 (test [P], approved with AC-29, EV-77: any ejection in a primary E05 run), matched runs with it off
are made for HALB and Least Requests; the primary results are kept and their interpretation
qualified. Ablation: HALB error awareness on/off × passive ejection on/off, scenarios and run counts
set in PB-29.

## 12. Approval list

| Needed by | Item | State |
|---|---|---|
| PB-54 | §3 table: mix, steps, sustainable rule, two-worker margin | approved EV-149 |
| PB-49 | burst count mechanism and signal pair; delay and count bounds | [P] OQ-51; [D] OQ-14 |
| PB-50 | offered load, warm-up 30 s, duration formula, fault timings and the ranges of `o` and `u`, faulted worker, exposure rule, `lrt` in PF5 (§4), repetitions and seeds, invalid-run rule (§6). Approved earlier: PF2 length variation and the 70 s minimum | approved EV-154 |
| PB-50 | F and R averaging and 20 s window, X-1 to X-5, J, δF, δR, w, screening cut, spread and tie rules (§7) | approved EV-154 |
| PB-51 | interval, n, W, s, T, evaluation budget, PF4 delay and timing | approved EV-168 (OQ-48) |
| PB-52 | pass rule and action on failure (§8) | approved EV-154 |
