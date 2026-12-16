"""Run the PB-26 evaluation runs for E03 (spike) and E04 (mixed work); plan fixed in EV-240.

The guards, the lab lock, the Docker check and the record checks are PB-25's: this module only supplies the plan.
"""
import argparse
import os
import random
import subprocess
import sys

import lablock
import pb24
import pb25

ROOT, RESULTS, POLICIES, BLOCKS = pb25.ROOT, pb25.RESULTS, pb25.POLICIES, pb25.BLOCKS
E03_RATE, E03_HIGH_RATE, E03_SECONDS = 2480, 5580, 180
E04_RATE, E04_SECONDS, E04_SEED = 2400, 60, 1
# What each scenario adds to pilot.sh's environment. HIGH_RATE is always set, "" for E04, so an exported HIGH_RATE
# in the owner's shell cannot turn an E04 run into a spike (pilot.sh treats "" as unset).
SCENARIOS = {
    "e03": dict(rate=E03_RATE, high=E03_HIGH_RATE, seconds=E03_SECONDS, mix="light"),
    "e04": dict(rate=E04_RATE, high=None, seconds=E04_SECONDS, mix="e04"),
}


def plan(prefix, blocks=BLOCKS):
    """Return [(run name, pilot.sh environment)] in run order: per block E03, then E04, each with its own policy order."""
    runs = []
    for block in sorted(set(blocks)):
        for scenario, spec in SCENARIOS.items():
            policies = list(POLICIES)
            # A string seed does not depend on PYTHONHASHSEED or on which blocks are selected.
            random.Random(f"pb26-{scenario}-{block}").shuffle(policies)
            for policy in policies:
                rates = "-".join(str(rate) for rate in (spec["rate"], spec["high"]) if rate)
                name = f"{prefix}-{scenario}-{rates}-{policy}-b{block}"
                config = "config/frozen/proxy-lrt-decay.json" if policy == "lrt-decay" else "config/frozen/proxy.json"
                # SEED is 1 for every run: it is the E04 request-mix seed, not the policy-order seed (E03 ignores it).
                env = pb24.pilot_env(name, spec["rate"], spec["seconds"], spec["mix"], "pool", "none", 200, config,
                                     seed=E04_SEED, policy=policy)
                runs.append((name, dict(env, RESULTS=RESULTS, SCENARIO=scenario.upper(), HIGH_RATE=str(spec["high"] or ""))))
    return runs


class Records(pb25.Records):
    def read(self, name, planned=None, **kwargs):
        run = super().read(name, planned, **kwargs)
        # pb24's load check does not know HIGH_RATE: a spike must be recorded as planned, a plain run without one.
        high = run.env["load"].get("high_rate_per_s")
        if planned is not None and high != (int(planned["HIGH_RATE"]) if planned["HIGH_RATE"] else None):
            raise ValueError(f"{name}: env.json high_rate_per_s {high!r} differs from the plan")
        return run


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    command = commands.add_parser("run")
    command.add_argument("prefix", type=pb24.identifier)
    command.add_argument("--block", type=int, nargs="+", action="extend", choices=BLOCKS)
    command.add_argument("--dry-run", action="store_true")
    report = commands.add_parser("report", help="read-only report on finished runs")
    report.add_argument("prefix", type=pb24.identifier, nargs="+")
    report.add_argument("--results", help="folder of the run folders (default: results/raw of the repository)")
    report.add_argument("--headline", action="append", metavar="PREFIX:B[,B...]")
    report.set_defaults(dry_run=True)  # read-only like --dry-run: __main__ takes no lab lock and runs no guards
    return parser.parse_args(argv)


def main(argv=None, root=ROOT):
    args = parse_args(argv)
    if args.command == "report":
        import pb26_report
        return pb26_report.main(args, plan, args.results or root / RESULTS)
    runs = plan(args.prefix, args.block or BLOCKS)
    try:
        if args.dry_run:
            pb25.refuse_unsafe(Records(root), runs)
            for name, env in runs:
                pb24.print_pilot(name, env)
            return 0
        return pb25.campaign(Records(root), runs)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        print(f"pb26: {error}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    if not parse_args().dry_run:
        try:
            pb25.refuse_env()  # before lablock.hold starts bash, which would already source BASH_ENV
        except ValueError as error:
            sys.exit(f"pb26: {error}")
        lablock.hold("pb26")
    sys.exit(main())
