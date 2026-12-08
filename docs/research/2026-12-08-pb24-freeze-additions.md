# PB-24: four configurations added to the freeze (AC-27, NFR-04)

Written 2026-12-08, after the calibration runs and the first freeze, before any evaluation run. Found by the
PB-24 risk review. Decided under the owner's 2026-12-08 delegation (EV-194); listed for owner review (OQ-128).
The seven files frozen first (EV-198) do not change.

## 1. Error awareness off (declared ablation, blueprint §04, AC-50)
`error_awareness` on/off × passive ejection on/off is a declared RQ2 ablation. Only the two "on" files existed.
- `proxy-halb-error-off.json`: `proxy.json` with `halb.error_awareness` false.
- `proxy-halb-error-off-passive-off.json`: `proxy-passive-off.json` with the same change.

## 2. Capacity weights for smooth weighted RR
Blueprint §04: "smooth weighted RR uses fixed capacity weights". The first freeze left every weight at 1, which
is right for equal workers and would make `wrr` equal to `rr` when one worker is weak (E05).
- **Equal workers:** weight 1 each (`proxy.json`, unchanged).
- **One weak worker (`deploy/weak-a.yaml`, `worker1`):** weights in proportion to the calibrated one-worker
  E04 rates: 800 (weak) and 1,700 (full), so `worker1` 8, `worker2` 17, `worker3` 17.
- Files: `proxy-weak-a.json` (`proxy.json` plus weights) and `proxy-weak-a-passive-off.json`
  (`proxy-passive-off.json` plus weights). Runs with the weak overlay use these for `rr`, `wrr`, `lr`, `lrt`,
  `p2c` and `halb`. Only `wrr` reads `weight`, so the other five behave as with the unweighted files.
- `lrt-decay` and the HALB ablation files do not read `weight` and are not duplicated.

## Alternatives not chosen
- Keep weight 1 and report `wrr` as equal to `rr`: wastes the baseline and contradicts "capacity weights".
- Weights from the CPU limits (1 : 2 : 2): a configured number, not a measurement; the measured ratio is 1 : 2.125.

## Limit
The weights use knowledge of which worker is weak, which HALB is not given. That favours `wrr`, not HALB.
H1 compares HALB with Least Requests and is not affected.
