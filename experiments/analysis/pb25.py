"""Run the PB-25 evaluation runs for E01 and E02 (plan fixed in EV-229)."""
import argparse
import json
import os
from pathlib import Path
import random
import signal
import subprocess
import sys
from unittest.mock import patch

import lablock
import pb24
from runs import read_runs

ROOT = Path(__file__).resolve().parents[2]
RESULTS = "results/raw"
POLICIES = ("rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay")
BLOCKS = (1, 2, 3, 4, 5)
E01_RATE = 6200
RATES = (3100, E01_RATE, 9300, 12400)  # blocks 1-3; blocks 4-5 run only E01_RATE
# Docker's NCPU and MemTotal. 8217731072 was the value of the calibration runs; 8322383872 is the value the owner
# accepted for E01 and E02 after a Docker reset (EV-232).
DOCKER = "8 8322383872"
NCPU, MEM_TOTAL = map(int, DOCKER.split())
DOCKER_TIMEOUT = 10  # seconds
# pilot.sh and the AC-power check may be replaced by fakes only when this variable is 1 (test_pb25.py sets it).
FAKES = "PB25_TEST_FAKES"
FAKED = ("PILOT_COMMAND", "HOST_PROBE")
# Inherited by pilot.sh: they can rewrite its variables, shadow docker, curl or sleep, or change the Docker platform.
# Never allowed, not even with FAKES.
INHERITED = ("BASH_ENV", "ENV", "SHELLOPTS", "BASHOPTS", "DOCKER_DEFAULT_PLATFORM")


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
        self.invalid = []

    def rows(self):
        try:
            return read_runs(self.root / "results/runs.csv")
        except FileNotFoundError:
            return []

    def existing_run(self, names, climbs=(), *, attempt_count=3):
        # Also any leftover entry that starts with the run name and a dot, such as <name>.driver.log.
        stems = {path.name.partition(".")[0] for path in self.results.iterdir()} if self.results.is_dir() else set()
        return super().existing_run(names, climbs, attempt_count=attempt_count) or next(
            (f"run {name}" for name in names if name in stems), None)

    def read(self, name, planned=None, **kwargs):
        for file in ("env.json", "checks.json"):  # a missing file or CSV row is reported by super().read
            path = self.results / name / file
            if path.is_file() and not isinstance(json.loads(path.read_text()), dict):
                raise ValueError(f"{name}: {file} is not a JSON object")
        run = super().read(name, planned, **kwargs)
        docker = run.env.get("docker")  # pilot.sh records null when docker info failed
        if not isinstance(docker, dict) or (docker.get("ncpu"), docker.get("mem_total_bytes")) != (NCPU, MEM_TOTAL):
            raise ValueError(f"{name}: env.json docker is {docker!r}, need ncpu {NCPU} and mem_total_bytes {MEM_TOTAL}")
        return run

    def pilot(self, name, env):
        # Docker is checked after the wait for the host, the last step before pilot.sh starts.
        wait, launch, codes = pb24.wait_for_host, pb24.wait_for_pilot, []

        def launched(*args, **kwargs):
            codes.append(launch(*args, **kwargs))
            return codes[-1]

        with patch.object(pb24, "wait_for_host", lambda: (wait(), check_docker(name))), \
                patch.object(pb24, "wait_for_pilot", launched):
            run = super().pilot(name, env)
        if not run.valid:
            self.invalid.append(f"{name}: {run.invalid_reason}")
            if codes[0][0] == 0:  # pilot.sh exits 1 for an invalid run
                raise ValueError(f"{name}: pilot exited 0 despite an invalid record")
        return run


def check_docker(name):
    try:
        found = subprocess.check_output(["docker", "info", "--format", "{{.NCPU}} {{.MemTotal}}"], text=True,
                                        timeout=DOCKER_TIMEOUT).strip()
    except subprocess.TimeoutExpired:
        raise ValueError(f"stopped before {name}: docker info did not answer in {DOCKER_TIMEOUT} s") from None
    if found != DOCKER:
        raise ValueError(f"stopped before {name}: Docker reports NCPU and MemTotal '{found}', need '{DOCKER}'"
                         " (8 CPUs, 8 GiB)")


def stop(signum, frame):
    raise SystemExit(128 + signum)


def refuse_env():
    """Guards that read only os.environ, so they can run before any child process starts."""
    fakes = [name for name in FAKED if name in os.environ]
    if fakes and os.environ.get(FAKES) != "1":
        raise ValueError(f"{', '.join(fakes)} set: a real campaign never uses fakes (tests set {FAKES}=1)")
    inherited = sorted(name for name in os.environ if name in INHERITED or name.startswith("BASH_FUNC_"))
    if inherited:
        raise ValueError(f"{', '.join(inherited)} set: a real campaign never inherits shell or Docker settings"
                         " that can change a run")


def refuse_unsafe(records, runs):
    """Read-only guards shared by the campaign and --dry-run."""
    refuse_env()
    records.refuse_existing([name for name, _ in runs])


def campaign(records, runs):
    refuse_unsafe(records, runs)
    records.commit = pb24.clean_commit(records.root)
    # SIGINT already raises KeyboardInterrupt; during a pilot, wait_for_pilot handles all three.
    previous = {signum: signal.signal(signum, stop) for signum in (signal.SIGTERM, signal.SIGHUP)}
    try:
        for name, env in runs:
            records.pilot(name, env)
    finally:
        for signum, handler in previous.items():
            signal.signal(signum, handler)
        if records.invalid:
            print("invalid runs:", *records.invalid, sep="\n", file=sys.stderr, flush=True)
    return 1 if records.invalid else 0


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
        import pb25_report  # here, not at the top: test_pb25_adversarial.py copies pb25.py without it
        return pb25_report.main(args, plan, args.results or root / RESULTS)
    runs = plan(args.prefix, args.block or BLOCKS)
    try:
        if args.dry_run:
            refuse_unsafe(Records(root), runs)
            for name, env in runs:
                pb24.print_pilot(name, env)
            return 0
        return campaign(Records(root), runs)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        print(f"pb25: {error}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    if not parse_args().dry_run:
        try:
            refuse_env()  # before lablock.hold starts bash, which would already source BASH_ENV
        except ValueError as error:
            sys.exit(f"pb25: {error}")
        lablock.hold("pb25")
    sys.exit(main())
