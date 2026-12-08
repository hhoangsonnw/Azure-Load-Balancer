"""Run the PB-24 CPU-cost measurements exactly as written in 2026-12-08-pb24-cpu-cost-method.md.

Kept outside experiments/ so that the runs share the campaign's git_commit. Reuses pb24's
host check, clean-tree check, run command and record reader. Usage:
    caffeinate -is python3 docs/research/2026-12-08-pb24-cost-runs.py cost|rate-check|generator-check [prefix]
"""

import json
import random
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "experiments" / "analysis"))
import pb24  # noqa: E402

RATE, SECONDS, VUS, BLOCKS = 150, 120, 50, 5
CHECK_RATE = 1000
CORE_LIMIT = {RATE: 0.7, CHECK_RATE: 0.85}
COMMIT = "3b067b797b8afe095da5856187565dd9677b66c9"


def rejection(records, run, rate):
    """Return why a run does not count (method section 4), or None."""
    row = run.row
    if not run.valid:
        return f"invalid: {run.invalid_reason}"
    expected = rate * SECONDS
    if row["successes"] != row["attempts"]:
        return f"failed requests: {row['attempts'] - row['successes']}"
    if row["successes"] < 10000 or abs(row["successes"] - expected) * 100 > expected:
        return f"successes {row['successes']} not within 1% of {expected}"
    workers = json.loads((records.results / run.name / "workers.json").read_text())
    cores = {name: workers[name].get("cpu_cores") for name in ("worker1", "worker2", "worker3")}
    if not all(isinstance(value, float) for value in cores.values()):
        return f"missing CPU reading: {cores}"
    if workers["worker1"]["throttled_periods"] != 0:
        return "worker1 was throttled"
    background = (cores["worker2"] + cores["worker3"]) / 2
    if cores["worker1"] > CORE_LIMIT[rate]:
        return f"worker1 used {cores['worker1']:.3f} cores, above {CORE_LIMIT[rate]}"
    if cores["worker1"] < 5 * background:
        return f"signal below 5 times background: {cores}"
    return None


def measure(records, scenario, run_id, mix, rate, seed):
    for attempt in (run_id, f"{run_id}-r2", f"{run_id}-r3"):
        env = pb24.pilot_env(scenario, rate, SECONDS, mix, "worker1", "none", VUS, pb24.CONFIG, seed)
        run = records.pilot(attempt, env)
        reason = rejection(records, run, rate)
        print(f"cost_run={attempt} {'ACCEPTED' if reason is None else 'REJECTED ' + reason}", flush=True)
        if reason is None:
            return
    raise SystemExit(f"{run_id}: third rejection; the stage yields no value")


def main(stage, prefix="pb24"):
    records = pb24.Records(ROOT)
    records.commit = pb24.clean_commit(ROOT)
    if records.commit != COMMIT:
        raise SystemExit(f"expected the campaign commit {COMMIT}, found {records.commit}")
    if stage == "cost":
        for block in range(1, BLOCKS + 1):
            order = ["light", "cpu", "io"]
            random.Random(block).shuffle(order)
            for mix in order:
                measure(records, f"{prefix}-cpucost-{mix}", f"{prefix}-cpucost-{mix}-b{block}", mix, RATE, block)
    elif stage == "rate-check":
        for block in range(1, 4):
            order = ["light", "io", "e04"]
            random.Random(block).shuffle(order)
            for mix in order:
                measure(records, f"{prefix}-cpurate-{mix}", f"{prefix}-cpurate-{mix}-b{block}", mix, CHECK_RATE, block)
    elif stage == "generator-check":
        for vus in (200, 400, 800):
            name = f"{prefix}-gencheck-v{vus}"
            run = records.pilot(name, pb24.pilot_env(name, 12300, 60, "light", "worker1", "none", vus, pb24.CONFIG))
            print(f"generator_check={name} valid={run.valid} dropped={run.row['dropped']} "
                  f"reason={run.invalid_reason}", flush=True)
    else:
        raise SystemExit(__doc__)
    print(f"STAGE COMPLETE {stage}", flush=True)


if __name__ == "__main__":
    main(*sys.argv[1:3]) if 2 <= len(sys.argv) <= 3 else sys.exit(__doc__)
