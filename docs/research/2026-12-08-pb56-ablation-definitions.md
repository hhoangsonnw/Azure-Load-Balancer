# PB-56: the three HALB ablations (AC-27, NFR-04, blueprint §04 and RQ2)

Written 2026-12-08, before implementation and before any HALB measurement. Definitions delegated by
the owner. No HALB performance result existed or was consulted.

Blueprint §04: "full HALB vs fixed weights, vs no request classes, vs minimum over all workers
instead of P2C". RQ2 compares paired P95 on E04 and E05 (E04 mix: 70% light, 20% CPU, 10% I/O).

## Shared rules
- Full HALB is the control. Each ablation is one boolean in the `halb` block, default `false`. With the three
  keys absent the primary file's hash is unaffected; an explicit `false` behaves the same but changes the
  hash (reworded after review, EV-195).
- **At most one** of the three may be `true`; the loader rejects a combination. They are also separate
  from `error_awareness` and `passive_health`, which stay as in the control.
- Unchanged in all three: score formula and soft saturation, latency EWMA factor 0.2 and idle decay,
  error term, degraded mode, CPU freshness limit 6 s, Least Requests fallback, slow start, health
  checks, connection settings, seed, load. `capacity_units` is also unchanged, except in B (rescaled).

## A. `fixed_weights`
- **Removed:** class-specific weight profiles.
- **Replacement:** every request uses the unweighted mean of the three profiles:
  C = 0.85/3, L = 1/3, A = 0.25, E = 0.40/3 (C / L / A / E).
- **Unchanged:** latency EWMA and reference per class; cost units per class.
- **Reading:** difference from full HALB = value of choosing weights by request class.
- **Why the mean:** it favours no class and was not picked from results. Any single class's profile
  would favour that class.
- **Caveat:** on the 70% light mix the plain mean also shifts the traffic-average weights (C up, L
  down against full HALB). State this with the result.

## B. `ignore_request_class`
- **Removed:** all class information inside HALB.
- **Replacement:** the mean weight vector of A; **one** latency EWMA per worker shared by all requests;
  one reference latency and one cost unit for every request.
- **Values in the frozen file:** all three costs = 10. `capacity_units` = round_half_up(10 × mean over
  the passing runs at the last step below the knee of Σ_c λ_c·W_c) (λ achieved rate, W mean latency,
  plan section 4; no earlier rounding). Full HALB uses the same runs with Σ_c λ_c·W_c·cost_c, so the
  active-work term keeps the same average scale; in-flight work is not the arrival mix.
  Reference latency = 0.7·r_light + 0.2·r_cpu + 0.1·r_io (E04 arrival mix, one shared average),
  rounded to 0.1 ms.
- **Validation:** the three `cost_units` must be equal, and the three `reference_latency_ms` equal, so no
  class information can enter through the file.
- **Reading:** difference from full HALB = value of knowing the request class at all. Difference from A =
  value of per-class latency and cost signals beyond the weight profiles.
- **Caveat:** the shared latency average mixes classes with very different latencies. That is part of
  not knowing the class, and must be stated with the result.

## C. `score_all_workers`
- **Removed:** sampling two workers (P2C).
- **Replacement:** score every admitted eligible worker; choose the lowest. Ties are broken uniformly at
  random with the policy's seeded sampler.
- **Same rules applied to all scored workers:** if any lacks CPU data fresher than 6 s, fall back to Least
  Requests and count it; the error term is dropped for the choice if any lacks an error estimate.
- **Unchanged:** weights, classes, costs, references, slow-start admission.
- **Reading:** difference from full HALB = effect of P2C against global minimum, with three workers only.
- **Caveats:** comparing three workers instead of two can raise the fallback rate; report it for both.
  One missing error estimate drops the error term and degraded multiplier for the whole choice, and a
  worker never chosen loses its estimate after 10 s, so C can switch error awareness off for every
  decision. **C is therefore read only on runs without upstream errors** (E04, E05 healthy), with the
  backend failure count reported; no omitted-term counter exists. The result does not generalize to
  larger pools.

## Not changed
Error awareness on/off × passive ejection on/off already exists (EV-64).

## Configuration validation and acceptance tests (PB-56)
1. Absent or `false` keys: the same seeded workload and signals give the same picks as before.
2. Each switch accepts only JSON booleans; unknown and repeated keys stay rejected.
3. Two switches `true`: load fails. `ignore_request_class` with unequal costs or references: load fails.
4. A: the score for each class uses the mean vector; per-class latency and cost still differ.
5. B: samples of different classes update one average; the pick does not depend on the class argument.
6. C: over many seeded picks C always chooses the best of three, while the control chooses it about
   2/3 of the time and otherwise the second best; ties spread across tied workers; one stale reading
   among all scored workers falls back and is counted.
7. Each switch changes `config_hash`.
8. C never scores a ramping worker that was not admitted.
9. C applies the degraded multiplier to all three scores when all have error estimates, and to none
   when one lacks it.
10. A and B with `error_awareness: false` set the error weight to zero without rescaling the others
    (as `Pick` does today).
