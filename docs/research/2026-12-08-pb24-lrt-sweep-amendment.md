# PB-24 amendment: `lrt` factor sweep uses 200 VUs (AC-27, NFR-01, NFR-03)

Written 2026-12-08, before any sweep run at 200 VUs. Amends sections 1 and 6 of
`2026-12-07-pb24-calibration-plan.md` for the sweep only.

## What happened (kept as recorded)
`pb24-lrt-a2-s1` (factor 0.2, seed 1, 2,000 requests/s, 50 VUs, `git_commit` 3b067b7):
`run_valid=false`, 4,272 dropped against 115,728 attempts. The campaign stopped there.
- k6 logged "Insufficient VUs, reached 50 active VUs".
- Generator CPU mean 25.5%, peak 28.4% of a 160% limit: not a CPU limit.
- Mean latency 17.0 ms, so about 34 VUs busy on average; bursts pass 50.
- `cpu` class p50 74.9 ms; worker CPU 0.34 / 0.52 / 0.29 of a core, none throttled.

**Seen before writing:** that run's figures, including p95 107 ms. It is not used for any value.

## Decision
- All 15 runs are repeated with **200 VUs**, the value plan section 1 already uses where 50 VUs would
  make the generator the limit. Everything else is unchanged: 2,000 requests/s, E04 mix, 60 s, seeds
  1 to 5, the same factor order, factors 0.1 / 0.2 / 0.5, tie 0.2, acceptance rules of section 6.
- Offered load does not change: arrival rate is constant, the VU number only caps requests in flight.
- A cap that drops requests also cuts off the slow tail, possibly unequally between factors, which
  could bias the P95 comparison.
- Run names `pb24v200-lrt-a<f>-s<seed>`; runner `2026-12-08-pb24-lrt-runs.py`, at `git_commit` 3b067b7.

## If it fails again
The first rejected run stops the sweep and **no factor is chosen from a partial sweep**. The cause is
investigated and any further change is written down before more data.

## What this does not settle
- Section 1 marks 50 VUs as the owner's choice. This changes it for the sweep only, under the owner's
  2026-12-08 delegation ("adopt a defensible bounded alternative ... documenting the decision before
  collecting replacement data"). Listed for owner review.
- Idle, reference, pool-climb and knee data were taken as planned and are not repeated.
- **Open for the evaluation design:** with 50 VUs, `lrt` may drop requests at E04-like loads. The
  evaluation VU number is not decided here.
- `values()` must expect 200 VUs for the sweep (with a test).

## Side check: pool `e04` capacity at 200 VUs (written before its data; changes no value)
The plan's pool `e04` climb (50 VUs) gave 4,000 requests/s; its final steps also logged "Insufficient
VUs", with workers near 0.80 of a core. One-worker climbs (200 VUs) gave 1,700 each, 5,100 for three.
- Run: `pb24.py climb pb24v200-pool-e04 --mix e04 --target pool --weak none --vus 200
  --proxy-config config/pb50/proxy-f5-c2000.json`, same climb rule, `git_commit` 3b067b7.
- **4,000 stays the recorded pool capacity** and the sweep rate stays 2,000, whatever the result.
  Plan section 2 accepts it. The side check only tells the owner how much the VU number matters before
  the E04 load is used.

## Second and last amendment: sweep at 1,000 requests/s (written 04:30, before its data)
`pb24v200-lrt-a2-s1` (factor 0.2, 200 VUs, 2,000 requests/s) was also rejected: 2,698 dropped of
120,000, p95 389 ms (107 ms at 50 VUs), `cpu` p95 558 ms, k6 again out of VUs, generator CPU peak 32%.
- **The first amendment's explanation was incomplete.** More VUs produced more queueing, not a valid
  run. Round Robin at 2,100 requests/s on the same pool: 0 dropped, p95 21.6 ms, `cpu` p95 6.1 ms.
  Plain `lrt` does not carry this load (interpretation: it sends bursts to one worker at a time).
- **Change:** all 15 runs at **25% of the e04 pool capacity = 1,000 requests/s** (plan section 6 marks
  the 50% as a proposal, not an owner choice), 200 VUs, all else unchanged. Names
  `pb24r1000-lrt-a<f>-s<seed>`, `git_commit` 3b067b7. The acceptance rules are unchanged.
- **If any run is rejected:** no further amendment. `lrt` keeps 0.2 (current value and tie default),
  recorded as **not calibrated**, with this evidence.
- **Reading:** a factor chosen at 25% load says nothing about `lrt` near 50% load or above.
  `values()` must expect 1,000 requests/s and 200 VUs.

## Correction (added 2026-12-08 after the risk review; the text above is unchanged)
The second amendment says plan section 6 marks the 50% load as a proposal, not an owner choice. That is
wrong: the owner approved the plan "including every [P] rule" (EV-187). The change to 25% therefore replaces
an approved rule. It was made under the owner's 2026-12-08 delegation (EV-194) and is listed for owner review
(OQ-127). The VU statement in the first amendment is already listed.
