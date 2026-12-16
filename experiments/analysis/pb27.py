"""Run the PB-27 evaluation runs for E05 (unequal capacity, H1); plan fixed in EV-243.

The guards, the lab lock, the Docker check and the record checks are PB-25's: this module only supplies the plan.
"""
import argparse
import random
import subprocess
import sys

import lablock
import pb24
import pb25

ROOT, RESULTS, POLICIES, BLOCKS = pb25.ROOT, pb25.RESULTS, pb25.POLICIES, pb25.BLOCKS
E05_RATE, E05_SECONDS, E05_SEED = 2940, 60, 1  # 0.7 x (2 x 1700 + 800) requests/s (EV-197, OQ-73); E04's duration and seed
# H1 compares these two. Only they get matched passive-off runs (AC-29, EV-67).
H1_POLICIES = ("halb", "lr")
WEAK = "a"  # worker1 at --cpus 0.5 (deploy/weak-a.yaml)


def plan(prefix, blocks=BLOCKS, passive_off=False):
    """Return [(run name, pilot.sh environment)] in run order: per block the seven policies, or only the matched
    passive-off HALB and Least Requests runs when passive_off is set."""
    runs = []
    for block in sorted(set(blocks)):
        policies = list(H1_POLICIES if passive_off else POLICIES)
        # A string seed does not depend on PYTHONHASHSEED or on which blocks are selected.
        random.Random(f"pb27-{'off-' if passive_off else ''}{block}").shuffle(policies)
        for policy in policies:
            name = f"{prefix}-e05-{E05_RATE}-{policy}{'-off' if passive_off else ''}-b{block}"
            # lrt-decay never reads `weight`, so proxy-lrt-decay.json is its file here too, as in E01 to E04.
            config = ("config/frozen/proxy-lrt-decay.json" if policy == "lrt-decay" else
                      f"config/frozen/proxy-weak-a{'-passive-off' if passive_off else ''}.json")
            env = pb24.pilot_env(name, E05_RATE, E05_SECONDS, "e04", "pool", WEAK, 200, config, seed=E05_SEED, policy=policy)
            runs.append((name, dict(env, RESULTS=RESULTS, SCENARIO="E05")))
    return runs


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    command = commands.add_parser("run")
    command.add_argument("prefix", type=pb24.identifier)
    command.add_argument("--block", type=int, nargs="+", action="extend", choices=BLOCKS)
    command.add_argument("--passive-off", action="store_true",
                         help="only the matched HALB and Least Requests runs with passive health off (after the report)")
    command.add_argument("--dry-run", action="store_true")
    report = commands.add_parser("report", help="read-only report on finished runs")
    report.add_argument("prefix", type=pb24.identifier, nargs="+")
    report.add_argument("--results", help="folder of the run folders (default: results/raw of the repository)")
    report.set_defaults(dry_run=True)  # read-only like --dry-run: __main__ takes no lab lock and runs no guards
    return parser.parse_args(argv)


def main(argv=None, root=ROOT):
    args = parse_args(argv)
    if args.command == "report":
        import pb27_report
        return pb27_report.main(args, plan, args.results or root / RESULTS)
    runs = plan(args.prefix, args.block or BLOCKS, args.passive_off)
    try:
        if args.dry_run:
            pb25.refuse_unsafe(pb25.Records(root), runs)
            for name, env in runs:
                pb24.print_pilot(name, env)
            return 0
        return pb25.campaign(pb25.Records(root), runs)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        print(f"pb27: {error}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    if not parse_args().dry_run:
        try:
            pb25.refuse_env()  # before lablock.hold starts bash, which would already source BASH_ENV
        except ValueError as error:
            sys.exit(f"pb27: {error}")
        lablock.hold("pb27")
    sys.exit(main())
