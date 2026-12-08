# Overnight handoff, 2026-12-08

Living document. Written while you were away; times are local (+07).
**Last updated:** 07:59, PB-24 merged and pushed; interactive UI (PB-57) planned, security review running.

## Executive summary
- **Calibration:** all runs finished 05:26. The campaign ended 03:18 (4 h 45 min); the `lrt` sweep
  passed on its third load setting (1,000 requests/s, 200 VUs, 15 of 15).
- **Cost units measured:** `light` 1, `cpu` **14**, `io` **1** (provisional 1 / 4 / 2).
- **PB-56 ablations:** done, independent review PASS.
- **PB-24:** done. Merged into `main` and pushed (`6584557`, local equals remote). Second review's two
  text edits applied; it gave no third pass (EV-202).
- **Interactive UI (PB-57):** backlog, requirements and plan committed; **nothing built yet**.

## Your instruction for this shift (summary of your message, about 00:50)
Work unattended: A finish the campaign, B complete PB-24, C merge, push and clean up only after the
gates pass, D build the interactive UI (risky tier; visual approval delegated; merge and push
authorized once it passes). Strict order. If blocked: document, preserve, continue safe independent
work. Never: force-push, rewrite history, delete evidence or owner work, weaken requirements, spend
on cloud, start PB-25.

**Second message (about 00:58):** you authorized replacing the cost method, deciding the three
ablations, and taking further bounded methodological decisions within that scope without asking.

## Plan for this shift
| Phase | State | What happens |
|---|---|---|
| A. Finish campaign | done | |
| B. Complete PB-24 | done | EV-196 to EV-202 |
| C. Merge, push, clean up | done | `make check` passed on the merged tree before the push |
| D. Interactive UI | doing | Branch `pb-57-interactive-lab-ui`, risky tier |

## PB-24 calibration results
Campaign 2026-12-07 22:33:15 to 2026-12-08 03:18, `git_commit` 3b067b7. All pilot data.
**136 runs, 42 `run_valid=false`** (mostly the failing steps that end each climb). Retried: failing
climb steps, twice each, by the plan. The campaign's own sweep stopped on its first run; the two
later sweep attempts and the pool side check are not in these counts.

| Value | Result | Status |
|---|---|---|
| Pool capacity `light` | 12,400 requests/s | Accepted by plan section 2; **workers only 0.13 core**, k6 reached 50 VUs |
| Pool capacity `e04` | 4,000 requests/s | Accepted by plan section 2; k6 reached 50 VUs, workers 0.80 core. Side check at 200 VUs: **4,800** (changes no value) |
| One worker, E04, full / weak (0.5 CPU) | 1,700 / 800 requests/s | Worker-limited (CPU 0.998 and 1.00 of limit): accepted |
| **E05 offered load** | 0.7 x (2 x 1,700 + 800) = **2,940 requests/s** | Confirmed |
| Reference latency light / cpu / io | **1.4 / 5.5 / 23.8 ms** (provisional 2 / 7 / 25) | From 10,600 successes each |
| **Cost units** light / cpu / io | **1 / 14 / 1** | 15 of 15 runs accepted first time; provisional 1 / 4 / 2 |
| Concurrent capacity | **7 units** (confirmed) | provisional 17. **Read the knee limitation below** |
| `lrt` factor | **0.1** (confirmed) | Median p95 21.035 / 21.049 / 21.073 ms for 0.1 / 0.2 / 0.5: **not a real difference**, see below |
| One worker `light` / `cpu` / `io` climbs | 12,200 / 300 / 6,500 | **Not used for any value** (old cost method) |

**Limitation:** 3 x 1,700 = 5,100 requests/s for single workers against 4,000 measured for the pool at
50 VUs. The pool value probably includes the virtual-user limit, not only worker capacity.

**Pool side check (04:55 to 05:26):** the same climb with 200 VUs gave 4,800 requests/s, 20% above
the recorded 4,000. So the pool value was limited partly by the virtual-user number. 4,000 stays, as
written before the run.

**`lrt` factor:** the rule (lowest median p95, tie 0.2) picks 0.1 by 0.014 ms, while runs of one
factor differ by up to 0.19 ms. At this load p95 is set by the `io` class's built-in wait, so the
sweep cannot tell the factors apart. The rule is applied as written. Because `lrt-decay` stays at
0.2, `lrt` at 0.1 needs a second configuration file and is a **reported confound** (your rule).

## Research insights (preliminary)
- **Measured:** one worker took 12,200 `light` requests/s on 0.29 of a core; 300 `cpu` requests/s on
  0.85 of a core, full at 400.
- **Measured (one run):** plain `lrt` at 2,000 requests/s gave `cpu` p50 74.9 ms; unloaded p50 is 5.5 ms,
  with workers averaging at most 0.52 of a core.
- **Interpretation:** `lrt` sends bursts to one worker at a time. Not proven; known concern (EV-56).
- **Assumption:** the generator on 2 cores, not the workers, limits all `light`-only rates.
- **Measured:** the `cpu`/`light` CPU-cost ratio is 13.8 at 150 requests/s, far above the provisional 4.
- **Measured (one run each):** at 2,000 requests/s plain `lrt` had p95 107 ms (50 VUs) and 389 ms
  (200 VUs); Round Robin at 2,100 had 21.6 ms. **This affects any later E04 comparison with `lrt`.**
- **Possible effect on HALB:** its active-work term uses cost units and capacity; both stay provisional.

## Autonomous decisions
| # | Question | Options | Chosen | Why, evidence, risk | Reversible |
|---|---|---|---|---|---|
| D1 | What may run during the campaign? | Parallel work; monitor only | Monitor and documents only | Load distorts measurements (NFR-01) | Yes |
| D2 | Stop the campaign after the cost-method failure? | Stop; finish | Finish | Later stages do not depend on cost units | Yes |
| D3 | Mac could sleep after the campaign | Leave; keep awake | `caffeinate -is` for 12 hours | No load | Yes |
| D4 | Replace the cost method myself? | (superseded) | You approved CPU time per request | | |
| D5 | UI if PB-24 stays blocked | Stop; continue; merge | Continue, no merge | Your blocker clause | Yes |
| D6 | Cost-run rate | Same rate for all classes; same CPU use | Same rate, 150 requests/s | `light` cannot reach equal CPU use; half the passing `cpu` rate. Risk: CPU per request depends on rate, so a 1,000 requests/s check is reported | Yes, before freeze |
| D7 | Background CPU | Separate idle runs; idle workers in the same run | `worker2` and `worker3` in the same run | Same window, probes and sampling, no extra runs | Yes |
| D8 | Weight vector for the ablations | One class's profile; mix-weighted; plain mean | Plain mean | Favours no class; chosen before any HALB result | Yes, before evaluation |
| D9 | One cost and reference for "no classes" | Plain mean; E04-mix weighted | E04-mix weighted | Keeps the same scale on the RQ2 workload with unchanged capacity | Yes, before evaluation |
| D10 | PB-56 risk tier | Normal; risky | Risky | It changes HALB scoring, like PB-20 to PB-22 | Yes |
| D11 | Reviewer BLOCK: cost value depends on the rate (`cpu`/`light` about 8 to 25) | 150/s for all; rates matched to each class's share; wait for you | Keep 150/s, disclose, add rate check at 1,000/s | Your "identical traffic conditions"; matched rates mix up class and rate. **Units describe low load.** Reviewer accepted | Yes, before the first evaluation run |
| D12 | Where do the cost runs sit in git history? | Commit method first; run at campaign commit | Run at 3b067b7, fix the documents by hash | All calibration data then share one `git_commit`, as the analysis requires | n/a |
| D13 | Ablation B scale | Mix-weighted cost; in-flight rescaling | All costs 10, capacity rescaled | Reviewer showed mix weighting would change how much in-flight work counts | Yes, before evaluation |
| D14 | Sweep stopped: 50 VUs exhausted (generator CPU 28%) | Keep factor 0.2 unswept; lower the rate; raise VUs | Repeat all 15 runs at 200 VUs, rate unchanged | Offered load unchanged; a VU cap cuts the slow tail unequally between factors. **Changes a value you chose (50 VUs), sweep only** | Yes |
| D16 | PB-56 branch while PB-24 is open | Same branch; own branch | `pb-56-halb-ablations` from `pb-24-calibrate-freeze`, merged back into it, not into `main` alone | One branch per item (OR-03); PB-24 depends on PB-56 | Yes |
| D15 | `lrt` also failed at 200 VUs (p95 389 ms; Round Robin at the same load 21.6 ms, 0 drops) | Keep 0.2 unswept; drop the 99% rule; sweep at 25% load | Sweep at 1,000/s, and no further attempt: if it fails, 0.2 stays, "not calibrated" | **Correction:** I first wrote that 50% was only a proposal; you had approved it with the plan (EV-187). This replaces your rule, under your delegation. Acceptance rules unchanged | Yes |
| D17 | PB-56: with one eligible worker, `score_all_workers` counted a fallback the control never counts | Keep; fix | Fixed (c134a68) | An ablation must not change what the control measures | Yes |
| D18 | Writing a switch as `false` changes `config_hash` | Treat as defect; accept | Accept; test expectation corrected | The hash covers file content by design (OR-09); the primary file omits the keys | Yes |
| D19 | Adversarial test expected the sweep rate to stay fixed if another pool climb is chosen | Change code; correct the test | Corrected the test | The amendment says 25% of the pool capacity; the output names the climb used | Yes |
| D20 | Remaining telemetry gaps found by QA | Fix all; fix the one that skips a check | Fixed the quoted CPU reading only | No rule bounds large latency numbers; the historical runner is evidence and the analysis rechecks it | Yes |
| D21 | Pool capacities limited by the test setup | Call them capacities; withhold; label and ask | Labelled, asked as OQ-125 | You said not to treat generator-limited rates as worker capacities | Yes |
| D22 | Review: two declared ablation files missing | Add; leave to PB-29 | Added | Must be frozen before evaluation (AC-27, AC-50) | Yes, before evaluation |
| D23 | Review: weighted RR frozen without weights | Weight 1; CPU-limit ratio; measured rates | 8 / 17 / 17 from measured one-worker rates | Not invented, strengthens a baseline, no effect on H1 | Yes, before evaluation |

**Frozen:** `config/frozen/` (eleven files; hashes in EV-198 and the entry for the additions). The lab config `config/proxy.compose.json`
still holds the old provisional values: it was not part of the freeze and was not changed.

## Interactive UI
- Design: `docs/superpowers/specs/2026-12-07-interactive-lab-ui-design.md`.
- Plan: `docs/superpowers/plans/2026-12-08-interactive-lab-ui.md`; criteria AC-57 to AC-60; NFR-30, NFR-31.
- Planning calls to check: EV-204 (port 18090, frozen files for method changes, no open-request number).
- Draft screens (public canvas, made-up data, **not rendered or reviewed**): https://claude.ai/artifact/6nNLxLrjoJBsACdwVef7aW
- Implementation, security controls, isolation, screenshots, run instructions: nothing exists yet.

## Engineering changes
- `experiments/analysis/pb24.py`: CPU-time cost units, amended sweep, E05 acceptance rule, class-free
  ablation values, strict telemetry types.
- `internal/router`: three HALB ablation switches (PB-56).
- `config/frozen/` and tests pinning their hashes.
- Last full check at c712cf4: `make check` exit 0, `gofmt -l .` empty.

## Git and repository status
- `main`: local and `origin/main` agree at `6584557` (PB-24 merge). README conflict with your rewrite was
  resolved by keeping your rewrite and adding the calibration facts.
- Removed: seven helper worktrees and nine merged branches. Left: one evidence folder from an earlier item
  under the Orca workspaces folder.
- Uncommitted on purpose: `.gitignore`, `results/runs.csv` (yours);
  `results/pilot/pb24v200-lrt.log` (its traceback holds your home folder path; public repo).
- Found, not touched: about 6.7 GB of untracked `pb50b` and `pb51` run folders under `results/pilot`
  and small `pb50qa`, `pb51smoke` folders under `results/raw` from earlier items.

## Cost-calibration method: why it failed and what replaces it
`light` on one worker: the worker used 0.28 of a core while k6 reached its 200 virtual users and,
in one run, 162% CPU against a 160% limit. The measured rate belongs to the load generator.
Replacement and acceptance rules, fixed before data: `docs/research/2026-12-08-pb24-cpu-cost-method.md`.
Cost units then mean **relative CPU demand only**; I/O waiting is not represented.
Ablations: `docs/research/2026-12-08-pb56-ablation-definitions.md`.
**Review:** first pass BLOCK on the method and FIX on the ablations; findings applied; second pass FIX
with exact corrections, applied. No third pass; the final PB-24 risk review covers them.

**Fixed before any new run (SHA-256, 01:07):**
- method `861c00ecaaba989ccaeeab77427a2e6b2d6023fe66cf7acbbd8066ca314fcf6d`
- driver `df11e07e3d1d771b550e40164fb445620e2df7cfb61b3ba5fa4d041fc50f71f7`
- ablations `4563df4190331ace0dc7ee73c087e025773609b3b7f067a979992b5f334af08e`

**Confirmed since:** the `io` climb also hit the generator limit (7,100 requests/s, generator CPU 203%
of a 160% limit).

### What the new measurements showed (04:28, `git_commit` 3b067b7)
CPU time per request at 150 requests/s, idle workers subtracted, 5 blocks:

| Class | Microseconds per request | Ratio to `light`: median (min to max) | Cost |
|---|---|---|---|
| `light` | 233 to 256 | 1 | 1 |
| `cpu` | 3,274 to 3,295 | 13.78 (12.85 to 14.14) | 14 |
| `io` | 280 to 294 | 1.20 (1.14 to 1.24) | 1 |

**Rate check at 1,000 requests/s (changes no value):** `light` costs 103 to 112 us, `io` 119 to 125 us.
`cpu` relative to `light` is then 29.7 (CPU at 150/s over `light` at 1,000/s) or 22.7 (from the mixed
runs). **So 14 describes low load; with 1,000 requests/s runs the ratio measured 22.4 to 32.1.**

**Generator check:** more virtual users gave **more** drops (200 / 400 / 800 VUs: 5,443 / 12,028 /
22,558; k6 CPU rose from 119% to 135% mean). The `light` limit is the load generator's processing,
not the number of virtual users.

**Effect on HALB (interpretation, not measured):** an in-flight `cpu` request now counts as 14 units
against a capacity of about 7, so one is enough to push the active-work term to about 0.67; `io`
counts the same as `light`.

### Knee limitation (needs your judgement before evaluation)
The knee rule (your choice: any class P95 above twice idle) fired at 600 requests/s on the **`light`**
class: 3.2 ms against a limit of 2.54 ms, with the worker at 0.40 of a core and `cpu` and `io` latency
unchanged. Idle-like `light` P95 itself ranged from 1.27 ms to 2.42 ms across runs, so the limit sits
inside ordinary noise. The same worker sustained 1,700 requests/s. **The rule is applied as written;**
changing it after seeing the data would be choosing the result.

## Owner review required
Nothing blocking. Before any evaluation run, decide whether you accept:
1. (OQ-127) Concurrent capacity from a knee set by the noisiest, cheapest class (see knee limitation).
2. (OQ-127) Cost units that describe low load (`cpu` 14, 22.4 to 32.1 measured with 1,000 requests/s runs).
3. 200 virtual users for the `lrt` sweep, and a pool `e04` capacity of 4,000 measured at 50 (4,800 at 200).
4. (OQ-127) `lrt` at 0.1 on a difference inside run-to-run noise, or keeping 0.2 instead.
5. (OQ-127) The `lrt` sweep ran at 25% of the pool rate, not the 50% you approved (1,000 instead of
   2,000 requests/s).
6. (OQ-128) Weighted RR weights 8 / 17 / 17 and two error-off files, added after the review. Weak-worker
   runs therefore use `proxy-weak-a.json`, a second exception to the one frozen `config_hash`.
7. **OQ-125 and OQ-126 block the evaluation design (PB-25):** pool capacities are limits of the test
   setup, and plain `lrt` gave no valid run at the 2,000 requests/s an E04 comparison would use.

## Next steps
1. Interactive UI: close the security review findings, build, QA, adversarial tests, screenshots, review.
2. Merge and push it only if AC-57 to AC-60 pass.
3. Stop before PB-25.
