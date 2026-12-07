"""PB-24 lrt sweep (second amendment: 1,000/s, 200 VUs), as written in 2026-12-08-pb24-lrt-sweep-amendment.md.

Usage: caffeinate -is python3 docs/research/2026-12-08-pb24-lrt-runs.py [prefix]
"""

import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "experiments" / "analysis"))
import pb24  # noqa: E402

RATE, VUS = 1000, 200  # 25% of the e04 pool capacity (4000); the 2000/s attempt is kept
COMMIT = "3b067b797b8afe095da5856187565dd9677b66c9"


def main(prefix="pb24r1000"):
    records = pb24.Records(ROOT)
    records.commit = pb24.clean_commit(ROOT)
    if records.commit != COMMIT:
        raise SystemExit(f"expected the campaign commit {COMMIT}, found {records.commit}")
    for name, env in pb24.fixed_stage("lrt", prefix, RATE):
        env["VUS"] = str(VUS)
        run = records.pilot(name, env)
        run.require_successes("lrt")  # raises, so a partial sweep never completes
        print(f"sweep_run={name} ACCEPTED p95_ms={run.row['p95_ms']}", flush=True)
    print("STAGE COMPLETE lrt", flush=True)


if __name__ == "__main__":
    main(*sys.argv[1:2])
