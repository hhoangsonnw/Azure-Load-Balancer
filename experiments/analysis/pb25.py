"""Run the PB-25 evaluation runs for E01 and E02 (plan fixed in EV-229)."""
import argparse
from pathlib import Path
import random
import subprocess
import sys

import lablock
import pb24
from runs import read_runs

ROOT = Path(__file__).resolve().parents[2]
RESULTS = "results/raw"
POLICIES = ("rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay")
BLOCKS = (1, 2, 3, 4, 5)
E01_RATE = 6200
RATES = (3100, E01_RATE, 9300, 12400)  # blocks 1-3; blocks 4-5 run only E01_RATE
# Docker's NCPU and MemTotal in every recorded calibration run.
DOCKER = "8 8217731072"


def plan(prefix, blocks=BLOCKS):
    """Return [(run name, pilot.sh environment)] in run order."""
    runs = []
    for block in sorted(set(blocks)):
        for rate in RATES if block <= 3 else (E01_RATE,):
            scenario = "E01" if rate == E01_RATE else "E02"
            policies = list(POLICIES)
            # A string seed does not depend on PYTHONHASHSEED or on which blocks are selected.
            random.Random(f"pb25-{block}-{rate}").shuffle(policies)
            for policy in policies:
                name = f"{prefix}-{scenario.lower()}-{rate}-{policy}-b{block}"
                config = "config/frozen/proxy-lrt-decay.json" if policy == "lrt-decay" else "config/frozen/proxy.json"
                env = pb24.pilot_env(name, rate, 60, "light", "pool", "none", 200, config, seed=block, policy=policy)
                runs.append((name, dict(env, RESULTS=RESULTS, SCENARIO=scenario)))
    return runs


class Records(pb24.Records):
    """pilot.sh puts results/raw run folders there, but their CSV in results/runs.csv."""

    def __init__(self, root):
        super().__init__(root)
        self.results = root / RESULTS

    def rows(self):
        try:
            return read_runs(self.root / "results/runs.csv")
        except FileNotFoundError:
            return []


def check_docker(name):
    found = subprocess.check_output(["docker", "info", "--format", "{{.NCPU}} {{.MemTotal}}"], text=True).strip()
    if found != DOCKER:
        raise ValueError(f"stopped before {name}: Docker reports NCPU and MemTotal '{found}', need '{DOCKER}'"
                         " (8 CPUs, 8 GiB)")


def campaign(records, runs):
    records.refuse_existing([name for name, _ in runs])
    records.commit = pb24.clean_commit(records.root)
    invalid = []
    try:
        for name, env in runs:
            check_docker(name)
            run = records.pilot(name, env)
            if not run.valid:
                invalid.append(f"{name}: {run.invalid_reason}")
    finally:
        if invalid:
            print("invalid runs:", *invalid, sep="\n", file=sys.stderr, flush=True)
    return 1 if invalid else 0


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    command = parser.add_subparsers(dest="command", required=True).add_parser("run")
    command.add_argument("prefix", type=pb24.identifier)
    command.add_argument("--block", type=int, nargs="+", action="extend", choices=BLOCKS)
    command.add_argument("--dry-run", action="store_true")
    return parser.parse_args(argv)


def main(argv=None, root=ROOT):
    args = parse_args(argv)
    runs = plan(args.prefix, args.block or BLOCKS)
    if args.dry_run:
        for name, env in runs:
            pb24.print_pilot(name, env)
        return 0
    try:
        return campaign(Records(root), runs)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        print(f"pb25: {error}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    if not parse_args().dry_run:
        lablock.hold("pb25")
    sys.exit(main())
