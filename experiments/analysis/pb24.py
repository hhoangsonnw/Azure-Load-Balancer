"""Run and score the PB-24 pilot calibration stages."""
import argparse
from copy import copy
from dataclasses import dataclass
from decimal import Decimal, InvalidOperation, ROUND_HALF_UP
import json
import math
import os
from pathlib import Path
import random
import re
import shlex
import signal
from statistics import mean, median
import subprocess
import sys
import time

import lablock
from pb50 import host_ready, wait_for_pilot
from runs import Missing, read_runs

ROOT = Path(__file__).resolve().parents[2]
RESULTS = "results/pilot"
CONFIG = "config/pb50/proxy-f5-c2000.json"
CLASSES = ("light", "cpu", "io")
FACTORS = ("0.1", "0.2", "0.5")
TARGETS = {"pool": "http://proxy:8080", "worker1": "http://worker1:8080"}
CLIMBS = {
    "pool": [("pool-light", "light", "pool", "none"), ("pool-e04", "e04", "pool", "none")],
    "one-worker": [("worker-none", "e04", "worker1", "none"), ("worker-weak", "e04", "worker1", "a")],
    "knee": [("knee", "e04", "worker1", "none")],
}
STAGES = ("pool", "one-worker", "idle", "knee", "reference", "lrt")
SECOND_CAPACITY = "amend-capacity-second"
SECOND_IDLE = "idle-f"
CAPACITY_START = 1100
AMEND_CLIMBS = {
    "amend-capacity": ("knee", "worker1", CAPACITY_START),
    "amend-pool": ("pool-e04", "pool", 4000),
    SECOND_CAPACITY: ("knee-f", "worker1", CAPACITY_START),
}
FIXED_STAGES = ("idle", "reference", "lrt")
CPU_SECONDS = 120
CPU_COST_RATE = 150
CPU_CHECK_RATE = 1000
ATTEMPT_LINE = re.compile(r"run_id=([a-z0-9-]+) rate=([0-9]+) duration=([0-9]+s) (PASS|FAIL)(?: .*)?")
# The load-only invalid reasons from internal/runrecord/record.go.
GENERATOR_CPU_REASON = r"generator CPU peak [0-9]+(?:\.[0-9]+)?(?:e[+-][0-9]+)?% exceeds [0-9]+%"
LOAD_REASON = re.compile(
    r"k6 exit code 99|dropped share exceeds 1% \([0-9]+ dropped, [0-9]+ attempts\)|"
    + GENERATOR_CPU_REASON
)
HOST_NETWORK_ERROR = re.compile(r"network is unreachable|no route to host|no such host", re.IGNORECASE)


def identifier(value):
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]*", value):
        raise argparse.ArgumentTypeError("expected [a-z0-9][a-z0-9-]*")
    return value


def decimal(value):
    result = Decimal(str(value))
    if not result.is_finite() or result < 0:
        raise ValueError(f"expected a non-negative number, got {value}")
    return result


def is_cpu_number(value):
    try:
        return type(value) in (Decimal, int) and math.isfinite(value)
    except (OverflowError, ValueError):
        return False


def round_half_up(value, unit="1"):
    return decimal(value).quantize(Decimal(unit), rounding=ROUND_HALF_UP)


def duration(rate):
    # Same 10,500-request buffer and 60-second floor as the PB-54 climb.
    return 10 * ((max(60, (10500 + rate - 1) // rate) + 9) // 10)


def attempts_for(name, step, count=3):
    first = f"{name}-{step}"
    return (first, *(f"{first}-r{attempt}" for attempt in range(2, count + 1)))


@dataclass
class ClimbProgress:
    rate: int = 100
    sustainable: int = 0
    coarse_failure: int = 0
    linear: bool = False

    def advance(self, passed):
        if passed:
            self.sustainable = self.rate
        if self.linear:
            self.rate = self.rate + 100 if passed else 0
            return
        if passed:
            if not self.coarse_failure:
                self.rate += 1000
                return
        elif self.coarse_failure or not self.sustainable:
            self.rate = 0
            return
        else:
            self.coarse_failure = self.rate
        fine_rate = self.sustainable + 100
        self.rate = fine_rate if fine_rate < self.coarse_failure else 0


def pilot_env(name, rate, seconds, mix, target, weak, vus, config, seed=1, policy="rr"):
    return {
        "RESULTS": RESULTS, "SCENARIO": name, "RATE": str(rate), "DURATION": f"{seconds}s",
        "MIX": mix, "TARGET": TARGETS[target], "WEAK": weak, "VUS": str(vus),
        "PROXY_CONFIG": config, "WORKER_CONFIG": "config/worker.json",
        "SEED": str(seed), "POLICY": policy, "WARMUP": "30s", "MIN_SUCCESS": "10000",
        "FAULTS": "", "ASSIGNMENT_LOG": "false",
    }


def pilot_cmd(name):
    return shlex.split(os.environ.get("PILOT_COMMAND", "experiments/pilot.sh")) + [name]


def print_pilot(name, env):
    assignments = [
        f'{key}="$LRT_RATE"' if key == "RATE" and value == "$LRT_RATE"
        else f"{key}={shlex.quote(value)}" for key, value in env.items()
    ]
    print(" ".join(assignments + [shlex.join(pilot_cmd(name))]))


def clean_commit(root):
    # Match the run inputs checked by internal/runrecord.GitCommit.
    status = subprocess.check_output([
        "git", "status", "--porcelain", "--untracked-files=all", "--",
        "cmd", "internal", "config", "deploy", "experiments", "go.mod", "go.sum",
    ], cwd=root, text=True)
    if status:
        raise ValueError(f"PB-24 requires clean run inputs:\n{status.rstrip()}")
    return subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip()


def wait_for_host():
    while True:
        ready, reason = host_ready()
        if ready:
            return
        print(reason, flush=True)
        time.sleep(5)


@dataclass
class Run:
    row: dict
    env: dict
    checks: dict

    @property
    def name(self):
        return self.row["run_id"]

    @property
    def valid(self):
        return self.row["run_valid"] == "true"

    @property
    def invalid_reason(self):
        reason = self.row["invalid_reason"]
        return reason.value if isinstance(reason, Missing) else reason

    def class_stat(self, cls, field):
        stats = self.checks.get("class_latency", {}).get(cls)
        if not isinstance(stats, dict) or field not in stats:
            raise ValueError(f"{self.name}: missing {cls} {field}")
        value = stats[field]
        if type(value) not in (Decimal, int):
            raise ValueError(f"{self.name}: invalid {cls} {field}, expected a JSON number")
        try:
            return decimal(value)
        except (ValueError, InvalidOperation) as error:
            raise ValueError(f"{self.name}: invalid {cls} {field}") from error

    def check_load(self, planned):
        fields = {
            "RATE": "rate_per_s", "DURATION": "duration", "MIX": "mix", "TARGET": "target",
            "WEAK": "weak", "VUS": "vus", "PROXY_CONFIG": "proxy_config", "WORKER_CONFIG": "worker_config",
            "SEED": "seed", "POLICY": "policy", "WARMUP": "warmup", "MIN_SUCCESS": "min_success", "FAULTS": "faults",
        }
        if (self.env.get("scenario") != planned["SCENARIO"] or self.row["scenario"] != planned["SCENARIO"]
                or any(str(self.env["load"].get(field)) != planned[key] for key, field in fields.items())):
            raise ValueError(f"{self.name}: recorded load differs from the PB-24 command")
        if self.row["offered_rps"] != int(planned["RATE"]):
            raise ValueError(f"{self.name}: offered rate differs from the PB-24 command")

    def require_successes(self, stage):
        successes, attempts = self.row["successes"], self.row["attempts"]
        if not self.valid or not isinstance(successes, int) or successes < 10000:
            raise ValueError(f"{self.name}: need a valid run with at least 10000 successes")
        mix = self.env["load"]["mix"]
        classes = CLASSES if mix == "e04" else (mix,)
        idle_p95 = {cls: self.class_stat(cls, "p95_ms") for cls in CLASSES} if stage == "idle" else None
        for cls in classes:
            count = self.class_stat(cls, "count")
            if stage == "reference" and count < 10000:
                raise ValueError(f"{self.name}: fewer than 10000 class successes")
            if count < 1:
                raise ValueError(f"{self.name}: no successful {cls} requests")
        if not isinstance(attempts, int) or attempts <= 0 or successes * 100 < attempts * 99:
            raise ValueError(f"{self.name}: need at least 99% success")
        return idle_p95

    def generator_evidence(self):
        peak = self.checks.get("generator_cpu_peak_pct", "unavailable")
        limit = self.checks.get("generator_cpu_limit_pct", "unavailable")
        workers = self.checks.get("worker_cpu_cores", {})
        if workers is not None and workers != "unavailable" and not isinstance(workers, dict):
            raise ValueError(f"{self.name}: malformed CPU telemetry, expected a worker CPU mapping")
        cores = workers.values() if isinstance(workers, dict) else ()
        if any(value is not None and value != "unavailable" and not is_cpu_number(value)
               for value in (peak, limit, *cores)):
            raise ValueError(f"{self.name}: malformed CPU telemetry, expected finite numbers")
        return {
            "run_id": self.name,
            "invalid_reason": self.invalid_reason,
            "generator_cpu_peak_pct": peak,
            "generator_cpu_limit_pct": limit,
            "dropped": self.row["dropped"] if isinstance(self.row["dropped"], int) else "unavailable",
            "worker_cpu_cores": workers,
        }


class Records:
    def __init__(self, root):
        self.root = root
        self.results = root / RESULTS
        self.commit = None

    def rows(self):
        try:
            return read_runs(self.results / "runs.csv")
        except FileNotFoundError:
            return []

    def read(self, name, planned=None, *, config_hashes=None):
        rows = [row for row in self.rows() if row["run_id"] == name]
        if len(rows) != 1:
            raise ValueError(f"{name}: expected one CSV row, found {len(rows)}")
        row = rows[0]
        folder = self.results / name
        env = json.loads((folder / "env.json").read_text())
        checks = json.loads((folder / "checks.json").read_text(), parse_float=Decimal)
        commit = env.get("git_commit")
        load = env.get("load")
        if (env.get("name") != name or not isinstance(commit, str) or not commit
                or row["git_commit"] != commit or row["run_valid"] not in ("true", "false")
                or checks.get("run_valid") is not (row["run_valid"] == "true")
                or not isinstance(load, dict)):
            raise ValueError(f"{name}: run record disagrees with runs.csv")
        recorded_hash = env.get("config_hash")
        if not isinstance(recorded_hash, str) or recorded_hash != row["config_hash"]:
            raise ValueError(f"{name}: config_hash in env.json disagrees with runs.csv")
        if self.commit is None:
            self.commit = commit
        if commit != self.commit:
            raise ValueError(f"{name}: git_commit {commit} differs from {self.commit}")
        run = Run(row, env, checks)
        if planned is not None:
            run.check_load(planned)
        if row["seed"] != str(load.get("seed")) or row["policy"] != load.get("policy"):
            raise ValueError(f"{name}: run record disagrees with runs.csv on seed or policy")
        if config_hashes is not None:
            paths = (env["load"]["proxy_config"], env["load"]["worker_config"])
            if paths not in config_hashes:
                config_hashes[paths] = self.current_config_hash(paths)
            if recorded_hash != config_hashes[paths]:
                raise ValueError(f"{name}: recorded config_hash differs from current config for {', '.join(paths)}")
        return run

    def current_config_hash(self, paths):
        output = subprocess.check_output(
            ["go", "run", "./cmd/runrecord", "identity", str(self.root), *paths],
            cwd=Path(__file__).resolve().parents[2], text=True,
        )
        _, config_hash = output.split()
        return config_hash

    def existing_run(self, names, climbs=(), *, attempt_count=3):
        paths = {path.name for path in self.results.iterdir()} if self.results.is_dir() else set()
        taken = paths | {row["run_id"] for row in self.rows()}
        for name in names:
            if name in taken:
                return f"run {name}"
        for name in climbs:
            pattern = re.compile(re.escape(name) + rf"-(?:[0-9]+(?:-r[2-{attempt_count}])?|climb\.log)")
            if any(pattern.fullmatch(entry) for entry in taken):
                return f"climb or run for {name}"
        return None

    def refuse_existing(self, names, climbs=(), *, attempt_count=3):
        if existing := self.existing_run(names, climbs, attempt_count=attempt_count):
            raise FileExistsError(f"refusing existing {existing}")

    def pilot(self, name, env):
        self.refuse_existing((name,))
        wait_for_host()
        if clean_commit(self.root) != self.commit:
            raise ValueError(f"{name}: git_commit changed during stage")
        result, interrupted = wait_for_pilot(pilot_cmd(name), cwd=self.root, env=dict(os.environ, **env))
        if interrupted == signal.SIGINT:
            raise KeyboardInterrupt
        if interrupted:
            raise SystemExit(128 + interrupted)
        if result in (129, 130, 143):
            raise SystemExit(result)
        if result < 0:
            raise SystemExit(128 - result)
        run = self.read(name, env)
        if result != 0 and run.valid:
            raise ValueError(f"{name}: pilot exited {result} despite a valid record")
        return run


def verdict(run, idle):
    labels = []
    if not run.valid:
        labels.append(f"invalid: {run.invalid_reason}")
    a, s = run.row["attempts"], run.row["successes"]
    if not isinstance(a, int) or not isinstance(s, int):
        labels.append("successes/attempts unavailable")
    else:
        if s < 10000:
            labels.append("successes below 10000")
        if a <= 0 or s * 100 < a * 99:
            labels.append("success share below 99%")
    knee = []
    if idle is not None and run.valid:
        for cls, limit in idle.items():
            p95 = run.class_stat(cls, "p95_ms")
            if p95 > 2 * limit:
                knee.append(f"{cls} p95 {p95} ms exceeds twice idle ({2 * limit} ms)")
    return labels, knee


def require_load_failures(records, name, runs):
    non_load = []
    for run in runs:
        if not run.valid and not all(LOAD_REASON.fullmatch(reason) for reason in run.invalid_reason.split("; ")):
            non_load.append(f"{run.name}: {run.invalid_reason}")
        try:
            with (records.results / run.name / "k6.log").open(errors="replace") as console:
                for line in console:
                    if match := HOST_NETWORK_ERROR.search(line):
                        non_load.append(f"{run.name}: host network error ({match.group()})")
                        break
        except OSError as error:
            non_load.append(f"{run.name}: could not read k6.log ({error.strerror})")
    if non_load:
        raise ValueError(f"{name}: rerun under a new name after non-load failures in the final step: "
                         + "; ".join(non_load))


def climb(records, name, mix, target, weak, vus, config, idle=None, dry_run=False, *, idle_name=None,
          start_rate=None):
    progress = ClimbProgress() if start_rate is None else ClimbProgress(rate=start_rate, linear=True)
    if dry_run:
        if progress.linear:
            print(f"# Start at {start_rate} requests/s and add 100 until a step fails."
                  " After a first-attempt failure, run both retries and require two passes.")
            print_pilot(attempts_for(name, start_rate)[0], pilot_env(
                name, start_rate, duration(start_rate), mix, target, weak, vus, config))
        else:
            print("# Start at 100 requests/s and add 1000 until a step fails; then add 100 from the last pass,"
                  " below the failed coarse rate. After a first-attempt failure, run both retries.")
            print_pilot(f"{name}-<rate>[-r2|-r3]", pilot_env(
                name, "<rate>", "<measured-seconds>", mix, target, weak, vus, config))
        return
    records.refuse_existing((), (name,))
    records.results.mkdir(parents=True, exist_ok=True)
    with (records.results / f"{name}-climb.log").open("x") as log:
        def emit(line):
            print(line, flush=True)
            print(line, file=log, flush=True)

        emit("Pass criterion: valid, >=10000 successes, >=99% success, and within any idle P95 limits.")
        if idle_name is not None:
            emit(f"idle_run={idle_name}")
        final_runs = []
        while rate := progress.rate:
            seconds = duration(rate)
            env = pilot_env(name, rate, seconds, mix, target, weak, vus, config)
            passes = 0
            runs = []
            for index, attempt in enumerate(attempts_for(name, rate)):
                try:
                    run = records.pilot(attempt, env)
                    base, knee = verdict(run, idle)
                except (OSError, ValueError, SystemExit, KeyboardInterrupt) as error:
                    emit(f"run_id={attempt} rate={rate} duration={seconds}s ERROR {error}")
                    emit("sustainable_rate=unavailable")
                    raise
                runs.append(run)
                result = "PASS" if not base and not knee else "FAIL"
                passes += result == "PASS"
                reasons = "; ".join(base + knee) or "criteria met"
                emit(f"run_id={attempt} rate={rate} duration={seconds}s {result} {reasons}")
                if index == 0 and passes:
                    break
            passed = passes >= (1 if index == 0 else 2)
            if not passed:
                final_runs = runs
            progress.advance(passed)
        try:
            require_load_failures(records, name, final_runs)
        except ValueError:
            emit("sustainable_rate=unavailable")
            raise
        emit(f"sustainable_rate={progress.sustainable or 'none'}")


def climb_command(name, mix, target, weak, vus, idle_run=None):
    args = ["experiments/climb.sh", name, "pb24", "--mix", mix, "--target", target,
            "--weak", weak, "--vus", str(vus), "--proxy-config", CONFIG]
    if idle_run is not None:
        args += ["--idle-run", idle_run]
    return args


def idle_run(records, prefix, *, config_hashes=None):
    name = f"{prefix}-idle"
    run = records.read(name, pilot_env(name, 20, duration(20), "e04", "worker1", "none", 50, CONFIG),
                       config_hashes=config_hashes)
    return run, run.require_successes("idle")


def replay_climb(records, name, mix, target, weak, idle=None, *, idle_name=None, config_hashes=None,
                 start_rate=None):
    log = (records.results / f"{name}-climb.log").read_text().splitlines()
    if idle_name is not None and [line for line in log if line.startswith("idle_run=")] != [f"idle_run={idle_name}"]:
        raise ValueError(f"{name}: climb log must record idle_run={idle_name}")
    steps = []
    vus = 50 if target == "pool" and start_rate is None else 200
    for line in log:
        if not line.startswith("run_id="):
            continue
        match = ATTEMPT_LINE.fullmatch(line)
        if match is None:
            raise ValueError(f"{name}: incomplete or malformed climb log")
        attempt, rate, seconds, status = match.groups()
        rate = int(rate)
        if rate == 0 or seconds != f"{duration(rate)}s":
            raise ValueError(f"{attempt}: unexpected duration in climb log")
        if not steps or steps[-1][0] != rate:
            steps.append((rate, []))
        entries = steps[-1][1]
        ids = attempts_for(name, rate)
        if len(entries) >= len(ids) or attempt != ids[len(entries)]:
            raise ValueError(f"{name}: out-of-order attempt {attempt}")
        run = records.read(attempt, pilot_env(name, rate, duration(rate), mix, target, weak, vus, CONFIG),
                           config_hashes=config_hashes)
        base, knee = verdict(run, idle)
        passed = not base and not knee
        if passed != (status == "PASS"):
            raise ValueError(f"{attempt}: run record disagrees with climb verdict")
        entries.append((run, passed, bool(knee)))

    progress = ClimbProgress() if start_rate is None else ClimbProgress(rate=start_rate, linear=True)
    passing = []
    final_entries = []
    if not steps:
        raise ValueError(f"{name}: no recorded climb attempts")
    for rate, entries in steps:
        if rate != progress.rate or len(entries) != (1 if entries[0][1] else 3):
            raise ValueError(f"{name}: incomplete climb at {rate} requests/s")
        successes = [run for run, passed, _ in entries if passed]
        passed = len(successes) >= (1 if len(entries) == 1 else 2)
        if passed:
            passing = successes
        else:
            final_entries = entries
        progress.advance(passed)
    if progress.rate:
        raise ValueError(f"{name}: incomplete climb, expected {progress.rate} requests/s")
    require_load_failures(records, name, (run for run, _, _ in final_entries))
    if log[-1] != f"sustainable_rate={progress.sustainable or 'none'}":
        raise ValueError(f"{name}: missing or inconsistent sustainable_rate")
    return progress.sustainable, passing, final_entries


def needs_saturation_decision(run, knee):
    drops, attempts = run.row["dropped"], run.row["attempts"]
    # Match runrecord's dropped share: drops / (requests + drops).
    return isinstance(drops, int) and drops > 0 and (
        not knee or (isinstance(attempts, int) and 99 * drops > attempts)
    )


def e05_saturated(sample, worker_limit, *, workers=("worker1",)):
    cores = sample["worker_cpu_cores"]
    readings = [cores.get(worker) for worker in workers] if isinstance(cores, dict) else [None]
    peak, limit = sample["generator_cpu_peak_pct"], sample["generator_cpu_limit_pct"]
    return all(is_cpu_number(value) for value in (*readings, peak, limit)) and (
        all(worker >= Decimal("0.95") * worker_limit for worker in readings) and 0 <= peak <= limit
    )


def usable_climb(name, replay, judgments, *, pool=False, worker_limit=None):
    rate, passing, end = replay
    try:
        failed = [run.generator_evidence() for run, passed, _ in end if not passed]
    except ValueError as error:
        raise ValueError(f"{name}: {rate} requests/s is a lower bound. {error}") from error
    evidence = json.dumps(failed, default=float)
    over_limit = any(
        isinstance(sample["generator_cpu_peak_pct"], (Decimal, int))
        and isinstance(sample["generator_cpu_limit_pct"], (Decimal, int))
        and sample["generator_cpu_peak_pct"] > sample["generator_cpu_limit_pct"]
        for sample in failed
    )
    if worker_limit is not None and not all(e05_saturated(sample, worker_limit) for sample in failed):
        raise ValueError(f"{name}: {rate} requests/s is a lower bound; each final-step failure needs "
                         f"worker1 CPU >= {Decimal('0.95') * worker_limit} cores and generator CPU within its limit. "
                         f"No E05 load derived. {evidence}")
    dropped = not pool and worker_limit is None and any(
        needs_saturation_decision(run, knee) for run, passed, knee in end if not passed
    )
    decision = None if pool or worker_limit is not None else judgments.get(name)
    if over_limit or (dropped and decision == "unsaturated"):
        raise ValueError(f"{name}: {rate} requests/s is a lower bound; generator limited. {evidence}")
    if dropped and decision is None:
        raise ValueError(f"{name}: {rate} requests/s is a lower bound pending owner saturation decision; "
                         f"supply --saturation {name}=saturated|unsaturated. {evidence}")
    if not rate:
        raise ValueError(f"{name}: no sustainable rate; {evidence}")
    return {
        "rate_rps": rate, "runs": [run.name for run in passing],
        "terminal_failures": failed, "owner_saturation_decision": decision,
    }


def pool_e04(records, name, judgments):
    rate = usable_climb(name, replay_climb(records, name, "e04", "pool", "none"), judgments, pool=True)
    return rate["rate_rps"] // 4


def fixed_stage(stage, prefix, sweep_rate=None, *, idle_suffix="idle"):
    if stage == "idle":
        name = f"{prefix}-{idle_suffix}"
        yield name, pilot_env(name, 20, duration(20), "e04", "worker1", "none", 50, CONFIG)
    if stage == "reference":
        for cls in CLASSES:
            name = f"{prefix}-reference-{cls}"
            yield name, pilot_env(name, 20, duration(20), cls, "pool", "none", 50, CONFIG)
    if stage == "lrt":
        for seed in range(1, 6):
            order = list(FACTORS)
            random.Random(seed).shuffle(order)
            for factor in order:
                name = f"{prefix}-lrt-a{factor[-1]}-s{seed}"
                yield name, pilot_env(name, sweep_rate, 60, "e04", "pool", "none", 200,
                                      f"config/pb24/proxy-lrt-{factor}.json", seed, "lrt")


def prefix_overrides(items, choices, flag):
    overrides = {}
    for item in items:
        name, _, replacement = item.partition("=")
        if name not in choices or name in overrides or not re.fullmatch(r"[a-z0-9][a-z0-9-]*", replacement):
            raise ValueError(f"use --{flag}-prefix {flag.upper()}=PREFIX once per known {flag}")
        overrides[name] = replacement
    return overrides


def climb_names(prefix, items=()):
    suffixes = [suffix for group in CLIMBS.values() for suffix, *_ in group]
    overrides = prefix_overrides(items, suffixes, "climb")
    return {suffix: f"{overrides.get(suffix, prefix)}-{suffix}" for suffix in suffixes}


def require_campaign_commit(records, scenarios):
    records.commit = clean_commit(records.root)
    for row in records.rows():
        if row["scenario"] in scenarios and row["git_commit"] != records.commit:
            raise ValueError(f"{row['run_id']}: git_commit differs from this stage's {records.commit}")


def run_stage(records, stage, prefix, judgments, dry_run, names=None, *, stage_prefixes=None):
    if stage in AMEND_CLIMBS:
        run_amend_stage(records, stage, prefix, dry_run)
        return
    names = names if names is not None else climb_names(prefix)
    prefixes = dict.fromkeys(FIXED_STAGES, prefix) | (stage_prefixes or {})
    stages = STAGES if stage == "all" else (stage,)
    if not dry_run:
        scenario_names = {name for s, chosen in prefixes.items() for name, _ in fixed_stage(s, chosen)}
        scenario_names.update(names.values())
        require_campaign_commit(records, scenario_names)
        fixed = [name for s in stages if s in prefixes for name, _ in fixed_stage(s, prefixes[s])]
        climbs = [names[suffix] for s in stages for suffix, *_ in CLIMBS.get(s, ())]
        records.refuse_existing(fixed, climbs)
    for stage in stages:
        if stage in CLIMBS:
            for suffix, mix, target, weak in CLIMBS[stage]:
                name = names[suffix]
                vus = 50 if target == "pool" else 200
                idle_name = f"{prefixes['idle']}-idle" if stage == "knee" else None
                args = climb_command(name, mix, target, weak, vus, idle_name)
                if dry_run:
                    print(shlex.join(args))
                    climb(records, name, mix, target, weak, vus, CONFIG, dry_run=True)
                else:
                    if clean_commit(records.root) != records.commit:
                        raise ValueError("git_commit changed during stage")
                    idle = idle_run(records, prefixes["idle"])[1] if stage == "knee" else None
                    climb(records, name, mix, target, weak, vus, CONFIG, idle, idle_name=idle_name)
            continue
        rate = None
        if stage == "lrt":
            pool_name = names["pool-e04"]
            rate = "$LRT_RATE" if dry_run else pool_e04(records, pool_name, judgments)
            if dry_run:
                print(f"# LRT_RATE is one quarter of the verified sustainable rate from {pool_name} (rounded down).")
            elif rate * 60 < 10000:
                raise ValueError(f"LRT cannot offer 10000 requests at {rate} requests/s in the approved 60s")
        for name, env in fixed_stage(stage, prefixes[stage], rate):
            if dry_run:
                print_pilot(name, env)
            else:
                run = records.pilot(name, env)
                run.require_successes(stage)


def capacity_work(run, cost_units):
    return sum(run.class_stat(cls, "count") * run.class_stat(cls, "mean_ms") * cost_units[cls]
               for cls in CLASSES)


def capacity_report(status, **evidence):
    return {"status": status, "units": None, "per_run_units": [], "ignore_class_units": None,
            "runs": [], "idle_run": None, "cpu_limit_ms": None, "knee_runs": []} | evidence


def second_attempt_report(result):
    if result["status"] in ("no knee", "no accepted value"):
        result.update(declared_limit_units=7, declared_limit_confirmed=False)
    return dict(result, second_attempt_after_first_result=True,
                first_attempt={"status": "no accepted value", "evidence": "EV-217",
                               "per_run_units_approx": [25.19, 23.82, 38.50]})


def amend_capacity(records, name, idle_name, idle, replay, config_hashes, *, collect, second=False):
    rate, passing, final = replay
    knee_runs = [run.name for run, _, above_limit in final if above_limit]
    result = capacity_report("no knee", idle_run=idle_name, cpu_limit_ms=2 * idle["cpu"], knee_runs=knee_runs)
    if not rate or len(knee_runs) < 2:
        result["reason"] = ("the first step failed" if not rate else
                            "fewer than two valid runs exceeded the CPU P95 limit at the failing step")
        return result

    names = attempts_for(name, rate, 5 if second else 3)
    seconds = duration(rate)
    env = pilot_env(name, rate, seconds, "e04", "worker1", "none", 200, CONFIG)
    # Two passes mean all three runs already exist, including the failed first attempt.
    if collect:
        for attempt in names[1 if len(passing) == 1 else 3:]:
            records.pilot(attempt, env)
    runs = [records.read(attempt, env, config_hashes=config_hashes) for attempt in names]
    costs = dict(zip(CLASSES, (1, 14, 1)))
    work, failures, cpu_failures = [], [], []
    for run in runs:
        base, knee = verdict(run, idle)
        problems = base if second else base + knee
        if problems:
            failures.append(f"{run.name}: {', '.join(problems)}")
            work.append(None)
        else:
            work.append(capacity_work(run, costs))
        if second and knee:
            cpu_failures.append(f"{run.name}: {', '.join(knee)}")
    measured_ms = seconds * 1000
    result.update(status="no accepted value", runs=list(names),
                  per_run_units=[value / measured_ms if value is not None else None for value in work])
    if failures:
        return dict(result, reason="; ".join(failures))
    if second:
        if len(cpu_failures) > 1:
            return dict(result, reason="more than one run exceeded the CPU P95 limit: " + "; ".join(cpu_failures))
        center = median(work)
        outliers = [name for name, value in zip(names, work) if 5 * abs(value - center) > center]
        if len(outliers) > 1:
            return dict(result, reason="more than one run differs from the median by more than 20%: "
                        + ", ".join(outliers))
    else:
        total = sum(work)
        # Compare against 20% of the mean without rounding either side.
        outliers = [name for name, value in zip(names, work) if 5 * abs(3 * value - total) > total]
        if outliers:
            return dict(result, reason="per-run value differs from the mean by more than 20%: " + ", ".join(outliers))
        center = mean(work)
    flat_costs = dict.fromkeys(CLASSES, 10)
    aggregate = median if second else mean
    flat_work = aggregate(capacity_work(run, flat_costs) for run in runs)
    return dict(result, status="accepted", units=int(round_half_up(center / measured_ms)),
                ignore_class_units=int(round_half_up(flat_work / measured_ms)))


def amend_pool(replay):
    rate, passing, final = replay
    failures = [run.generator_evidence() for run, passed, _ in final if not passed]
    label = "no result"
    if rate:
        workers = ("worker1", "worker2", "worker3")
        saturated = all(not re.search(GENERATOR_CPU_REASON, sample["invalid_reason"])
                        and e05_saturated(sample, 1, workers=workers) for sample in failures)
        label = "worker capacity" if saturated else "testbed limit"
    return {"rate_rps": rate or None, "label": label, "offered_rps": rate // 2 if rate else None,
            "runs": [run.name for run in passing], "terminal_failures": failures}


def amend_section(records, stage, prefix, config_hashes, *, collect=False, dry_run=False):
    suffix, target, start_rate = AMEND_CLIMBS[stage]
    name = f"{prefix}-{suffix}"
    idle_name, idle = None, None
    second = stage == SECOND_CAPACITY
    if stage != "amend-pool":
        idle_name, env = next(fixed_stage("idle", prefix, idle_suffix=SECOND_IDLE if second else "idle"))
        if dry_run:
            print_pilot(idle_name, env)
        else:
            if collect:
                records.pilot(idle_name, env)
            run = records.read(idle_name, env, config_hashes=config_hashes)
            if reasons := verdict(run, None)[0]:
                raise ValueError(f"{idle_name}: idle run failed: {'; '.join(reasons)}")
            idle = {"cpu": run.class_stat("cpu", "p95_ms")}
    if dry_run or collect:
        if dry_run and idle_name:
            print(f"# Judge only CPU P95, with a limit of twice the CPU P95 in {idle_name}.")
        climb(records, name, "e04", target, "none", 200, CONFIG, idle, dry_run,
              idle_name=idle_name, start_rate=start_rate)
    if dry_run:
        if second:
            print(f"# Below a confirmed knee, keep the climb's attempts, then fill unused {name}-<rate>-r2"
                  " through -r5 names to reach five runs, using the same load and duration.")
        elif idle_name:
            print(f"# Below a confirmed knee, fill any unused {name}-<rate>-r2 and -r3 attempts"
                  " to reach three runs, using the same load and duration.")
        return None
    replay = replay_climb(records, name, "e04", target, "none", idle, idle_name=idle_name,
                          config_hashes=config_hashes, start_rate=start_rate)
    if idle_name:
        result = amend_capacity(records, name, idle_name, idle, replay, config_hashes, collect=collect, second=second)
        return second_attempt_report(result) if second else result
    return amend_pool(replay)


def run_amend_stage(records, stage, prefix, dry_run):
    if not dry_run:
        idle_name = f"{prefix}-idle"
        climb_names = {stage: f"{prefix}-{suffix}" for stage, (suffix, _, _) in AMEND_CLIMBS.items()}
        second_climb = climb_names.pop(SECOND_CAPACITY)
        if stage == SECOND_CAPACITY:
            idle_name = f"{prefix}-{SECOND_IDLE}"
            log_suffix = f"-{AMEND_CLIMBS[SECOND_CAPACITY][0]}-climb.log"
            archived = copy(records)
            for log in sorted(records.results.glob(f"*{log_suffix}")):
                archived_prefix = log.name.removesuffix(log_suffix)
                archived.commit = None
                status = amend_values(archived, archived_prefix, second_attempt=True)["capacity"]["status"]
                if status in ("accepted", "no knee", "no accepted value"):
                    raise FileExistsError(f"refusing existing run {archived_prefix}-{SECOND_IDLE}: "
                                          f"section F for prefix {archived_prefix} completed with status {status}")
            require_campaign_commit(records, {idle_name, second_climb})
            records.refuse_existing((idle_name,), (second_climb,), attempt_count=5)
        else:
            require_campaign_commit(records, {idle_name, *climb_names.values()})
            records.refuse_existing((idle_name,) if stage == "amend-capacity" else (), (climb_names[stage],))
    result = amend_section(records, stage, prefix, {}, collect=not dry_run, dry_run=dry_run)
    if result is not None:
        print(json.dumps(result, indent=2, default=float))
        if result.get("status") == "no knee" or result.get("label") == "no result":
            print("Ask the owner before choosing a value.")


def amend_values(records, prefix, *, second_attempt=False):
    if second_attempt:
        name = f"{prefix}-{AMEND_CLIMBS[SECOND_CAPACITY][0]}"
        existing = records.existing_run((f"{prefix}-{SECOND_IDLE}",), (name,), attempt_count=5)
        if not existing:
            result = capacity_report("not collected", reason=f"{prefix}: no second-attempt runs collected")
        else:
            try:
                return {"capacity": amend_section(records, SECOND_CAPACITY, prefix, {})}
            except (OSError, ValueError, InvalidOperation, KeyError, subprocess.SubprocessError) as error:
                result = capacity_report("refused", reason=str(error))
        return {"capacity": second_attempt_report(result)}

    capacity = records.existing_run((f"{prefix}-idle",), (f"{prefix}-knee",))
    pool = records.existing_run((), (f"{prefix}-pool-e04",))
    if not capacity and not pool:
        raise ValueError(f"{prefix}: no amendment runs collected")
    config_hashes = {}
    report = {
        "capacity": capacity_report("not collected"),
        "e04_pool": {
            "status": "not collected", "rate_rps": None, "label": None, "offered_rps": None,
            "runs": [], "terminal_failures": [],
        },
    }
    for section, stage, collected in (("capacity", "amend-capacity", capacity), ("e04_pool", "amend-pool", pool)):
        if collected:
            previous_commit = records.commit
            try:
                report[section] = amend_section(records, stage, prefix, config_hashes)
            except (OSError, ValueError, InvalidOperation, KeyError, subprocess.SubprocessError) as error:
                # A refused section must not establish the campaign commit.
                records.commit = previous_commit
                report[section] = {"status": "refused", "error": str(error)}
    return report


def lrt_winner(sweep, choice):
    medians = {factor: sweep[factor]["median_p95_ms"] for factor in FACTORS}
    best = min(medians.values())
    winners = [factor for factor in FACTORS if medians[factor] == best]
    if len(winners) == 2 and "0.2" not in winners:
        if choice not in winners:
            raise ValueError(f"LRT median P95s (ms) {json.dumps(medians, default=float)}; "
                             "supply owner's --lrt-tie-choice 0.1 or 0.5")
        return choice
    if choice is not None:
        raise ValueError("--lrt-tie-choice applies only when 0.1 and 0.5 tie below 0.2")
    return winners[0] if len(winners) == 1 else "0.2"


def cpu_measurement(records, run, rate, core_limit):
    if not run.valid:
        raise ValueError(f"invalid: {run.invalid_reason}")
    successes, attempts = run.row["successes"], run.row["attempts"]
    if not isinstance(successes, int) or not isinstance(attempts, int) or successes != attempts:
        raise ValueError(f"failed requests or missing counts: {successes} successes / {attempts} attempts")
    expected = rate * CPU_SECONDS
    if successes < 10000 or abs(successes - expected) * 100 > expected:
        raise ValueError(f"{successes} successes; need at least 10000 and within 1% of {expected}")
    try:
        workers = json.loads((records.results / run.name / "workers.json").read_text(), parse_float=Decimal)
    except FileNotFoundError:
        workers = {}
    if not isinstance(workers, dict):
        raise ValueError("missing CPU readings")
    samples = [workers.get(worker, {}) for worker in ("worker1", "worker2", "worker3")]
    cores = [sample.get("cpu_cores") if isinstance(sample, dict) else None for sample in samples]
    if not all(is_cpu_number(value) and value >= 0 for value in cores):
        raise ValueError(f"missing CPU readings or invalid values: {cores}.")
    throttled = samples[0].get("throttled_periods")
    if type(throttled) is not int or throttled != 0:
        raise ValueError("worker1 was throttled or its throttled-period count is missing")
    worker, idle2, idle3 = map(Decimal, cores)
    background = (idle2 + idle3) / 2
    if worker > core_limit:
        raise ValueError(f"worker1 used {worker} cores, above {core_limit}")
    if worker == 0 or worker < 5 * background:
        raise ValueError(f"worker1 signal missing or below 5 times background: {worker} versus {background}")
    net = worker - background
    return {"run_id": run.name, "successes": successes, "background_cores": background,
            "net_worker1_cores": net, "cpu_seconds_per_request": net * CPU_SECONDS / successes}


def cpu_block_run(records, run_ids, scenario, mix, block, rate, limit, config_hashes):
    env = pilot_env(scenario, rate, CPU_SECONDS, mix, "worker1", "none", 50, CONFIG, block)
    rejected = []
    attempts = attempts_for(scenario, f"b{block}")
    for name in attempts:
        if name not in run_ids:
            failure = f"missing {name}"
            break
        run = records.read(name, env, config_hashes=config_hashes)
        try:
            sample = cpu_measurement(records, run, rate, limit)
        except ValueError as error:
            rejected.append({"run_id": name, "reason": str(error)})
        else:
            if rejected:
                sample["rejected"] = rejected
            return sample, None
    else:
        failure = "third rejection"
    details = "; ".join(f"{run['run_id']} {run['reason']}" for run in rejected)
    return None, f"{attempts[0]}: {failure}; stage yields no value for this block" + (f"; {details}" if details else "")


def cpu_ratio(numerator, denominator):
    # Both measurements use 120 seconds. Cancel duration and divide only once.
    return (numerator["net_worker1_cores"] * denominator["successes"]
            / (denominator["net_worker1_cores"] * numerator["successes"]))


def cpu_cost_values(records, prefix, config_hashes):
    run_ids = {row["run_id"] for row in records.rows()}
    measured = {cls: [] for cls in CLASSES}
    for block in range(1, 6):
        for cls in CLASSES:
            run, problem = cpu_block_run(records, run_ids, f"{prefix}-cpucost-{cls}", cls, block,
                                         CPU_COST_RATE, Decimal("0.7"), config_hashes)
            if problem:
                raise ValueError(problem)
            measured[cls].append(run)
    costs = {}
    for cls, runs in measured.items():
        ratios = [cpu_ratio(run, light) for run, light in zip(runs, measured["light"])]
        costs[cls] = {"units": max(1, int(round_half_up(median(ratios)))), "runs": runs,
                      "block_ratios": ratios, "min_ratio": min(ratios), "max_ratio": max(ratios)}

    rate_check = None
    if any(name.startswith(f"{prefix}-cpurate-") for name in run_ids):
        rate_check = {"offered_rps": CPU_CHECK_RATE, "blocks": [], "incomplete": []}
        for block in range(1, 4):
            runs = {}
            for mix in ("light", "io", "e04"):
                try:
                    run, problem = cpu_block_run(records, run_ids, f"{prefix}-cpurate-{mix}", mix, block,
                                                 CPU_CHECK_RATE, Decimal("0.85"), config_hashes)
                except (OSError, ValueError) as error:
                    run, problem = None, str(error)
                if problem:
                    rate_check["incomplete"].append(problem)
                else:
                    runs[mix] = run
            result = {"block": block, "runs": runs}
            if len(runs) == 3:
                light, io, mixed = (runs[mix] for mix in ("light", "io", "e04"))
                result.update(
                    cpu_150_to_light_1000=cpu_ratio(measured["cpu"][block - 1], light),
                    io_to_light_1000=cpu_ratio(io, light),
                    implied_cpu_seconds_per_request=(
                        mixed["net_worker1_cores"] - 700 * light["cpu_seconds_per_request"]
                        - 100 * io["cpu_seconds_per_request"]
                    ) / 200,
                )
            rate_check["blocks"].append(result)
    return costs, rate_check


def values(records, prefix, judgments, lrt_tie_choice=None, names=None, *, stage_prefixes=None):
    names = names if names is not None else climb_names(prefix)
    prefixes = dict.fromkeys(FIXED_STAGES, prefix) | (stage_prefixes or {})
    climbs = {}
    diagnostics = []
    knee_replay = None
    config_hashes = {}
    idle, idle_p95 = idle_run(records, prefixes["idle"], config_hashes=config_hashes)
    for stage, group in CLIMBS.items():
        for suffix, mix, target, weak in group:
            name = names[suffix]
            try:
                replay = replay_climb(records, name, mix, target, weak, idle_p95 if stage == "knee" else None,
                                      idle_name=idle.name if stage == "knee" else None, config_hashes=config_hashes)
                worker_limit = (Decimal("0.5") if weak == "a" else Decimal("1.0")) if stage == "one-worker" else None
                climbs[suffix] = usable_climb(name, replay, judgments, pool=target == "pool", worker_limit=worker_limit)
            except ValueError as error:
                diagnostics.append(str(error))
                continue
            if stage == "knee":
                knee_replay = replay
    if diagnostics:
        raise ValueError("\n".join(diagnostics))

    _, passing, end = knee_replay
    knee_runs = [run.name for run, _, knee in end if knee]
    if len(knee_runs) < 2:
        raise ValueError(f"{names['knee']}: terminal step did not exceed twice idle P95 in two valid runs")
    costs, rate_check = cpu_cost_values(records, prefixes.get("cpucost", prefix), config_hashes)
    seconds = duration(climbs["knee"]["rate_rps"])

    def capacity(cost_units):
        total = mean(capacity_work(run, cost_units) for run in passing)
        return int(round_half_up(total / (1000 * seconds)))

    reference = {}
    for name, env in fixed_stage("reference", prefixes["reference"]):
        run = records.read(name, env, config_hashes=config_hashes)
        run.require_successes("reference")
        cls = env["MIX"]
        reference[cls] = {"ms": round_half_up(run.class_stat(cls, "p50_ms"), "0.1"), "run": name}
    shared_reference = round_half_up(sum(reference[cls]["ms"] * weight for cls, weight in zip(
        CLASSES, (Decimal("0.7"), Decimal("0.2"), Decimal("0.1"))
    )), "0.1")
    for item in reference.values():
        item["ms"] = float(item["ms"])
    flat_costs = dict.fromkeys(CLASSES, 10)

    sweep_rate = climbs["pool-e04"]["rate_rps"] // 4
    sweep = {factor: {"runs": [], "p95_ms": []} for factor in FACTORS}
    for name, env in fixed_stage("lrt", prefixes["lrt"], sweep_rate):
        run = records.read(name, env, config_hashes=config_hashes)
        run.require_successes("lrt")
        factor = Path(env["PROXY_CONFIG"]).stem.removeprefix("proxy-lrt-")
        sweep[factor]["runs"].append(name)
        sweep[factor]["p95_ms"].append(decimal(run.row["p95_ms"]))
    for results in sweep.values():
        p95 = results["p95_ms"]
        results.update(median_p95_ms=median(p95), spread_p95_ms=max(p95) - min(p95))
    factor = lrt_winner(sweep, lrt_tie_choice)

    e05 = Decimal("0.7") * (2 * climbs["worker-none"]["rate_rps"] + climbs["worker-weak"]["rate_rps"])
    return {
        "git_commit": records.commit,
        "rr_capacity": {mix: climbs[f"pool-{mix}"] for mix in ("light", "e04")},
        "cost_units": costs,
        "cost_scope": "CPU demand per request at 150 requests/s, relative to light. At higher load, "
                      "light and io cost less CPU per request, increasing the relative cost of cpu.",
        **({"cpu_rate_check": rate_check} if rate_check is not None else {}),
        "concurrent_capacity": {"units": capacity({cls: cost["units"] for cls, cost in costs.items()}),
                                "runs": [run.name for run in passing],
                                "last_below_knee": climbs["knee"], "knee_runs": knee_runs,
                                "idle_run": idle.name, "idle_p95_ms": idle_p95},
        "reference_latency": reference,
        "ignore_request_class": {"cost_units": flat_costs, "capacity_units": capacity(flat_costs),
                                 "reference_latency_ms": dict.fromkeys(CLASSES, float(shared_reference))},
        "lrt": {"factor": float(factor), "lrt_decay_factor": 0.2, "confound": factor != "0.2",
                "offered_rps": sweep_rate, "pool_capacity_runs": climbs["pool-e04"]["runs"],
                "owner_tie_choice": lrt_tie_choice, "factors": sweep},
        "e05": {"offered_rps": int(round_half_up(e05, "1E+1")),
                "unweakened": climbs["worker-none"], "weak": climbs["worker-weak"]},
    }


def saturation_options(items):
    options = {}
    for item in items:
        name, _, decision = item.partition("=")
        if not name or decision not in ("saturated", "unsaturated") or name in options:
            raise ValueError("use --saturation CLIMB=saturated|unsaturated once per climb")
        options[name] = decision
    return options


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    stage = commands.add_parser("run")
    stage.add_argument("stage", choices=(*STAGES, "all", *AMEND_CLIMBS))
    stage.add_argument("--dry-run", action="store_true")
    report = commands.add_parser("values")
    report.add_argument("--lrt-tie-choice", choices=("0.1", "0.5"))
    amended = commands.add_parser("amend-values")
    amended.add_argument("--prefix", default="pb24", type=identifier)
    amended.add_argument("--second-attempt", action="store_true", help="report the section F capacity attempt")
    for command in (stage, report):
        command.add_argument("--prefix", default="pb24", type=identifier)
        command.add_argument("--climb-prefix", action="append", default=[], metavar="CLIMB=PREFIX",
                             help="use a different prefix for one climb suffix, e.g. knee=pb24-retry")
        command.add_argument("--stage-prefix", action="append", default=[], metavar="STAGE=PREFIX",
                             help="use a different prefix for idle, reference, lrt or (values only) cpucost")
        command.add_argument("--saturation", action="append", default=[], metavar="CLIMB=DECISION")
    single = commands.add_parser("climb")
    single.add_argument("name", type=identifier)
    single.add_argument("--mix", required=True, choices=(*CLASSES, "e04"))
    single.add_argument("--target", required=True, choices=TARGETS)
    single.add_argument("--weak", required=True, choices=("none", "a"))
    single.add_argument("--vus", required=True, type=int)
    single.add_argument("--proxy-config", required=True)
    single.add_argument("--dry-run", action="store_true")
    limits = single.add_mutually_exclusive_group()
    limits.add_argument("--idle-run", type=identifier)
    limits.add_argument("--idle-p95", nargs=3, metavar=("LIGHT", "CPU", "IO"))
    return parser, parser.parse_args()


def main(parsed=None):
    parser, args = parse_args() if parsed is None else parsed
    records = Records(ROOT)
    try:
        if args.command == "climb":
            if args.vus <= 0:
                raise ValueError("--vus must be positive")
            idle = None
            if args.idle_p95 is not None:
                idle = dict(zip(CLASSES, map(decimal, args.idle_p95)))
            if not args.dry_run:
                records.commit = clean_commit(ROOT)
                if args.idle_run:
                    source = records.read(args.idle_run)
                    idle = source.require_successes("idle")
            climb(records, args.name, args.mix, args.target, args.weak, args.vus,
                  args.proxy_config, idle, args.dry_run, idle_name=args.idle_run)
        elif args.command == "amend-values":
            report = amend_values(records, args.prefix, second_attempt=args.second_attempt)
            print(json.dumps(report, indent=2, default=float))
            errors = [section.get("error") or section["reason"] for section in report.values()
                      if section.get("status") == "refused"]
            if errors:
                parser.exit(1, "".join(f"pb24: {error}\n" for error in errors))
        elif args.command == "run" and args.stage in AMEND_CLIMBS:
            if args.climb_prefix or args.stage_prefix or args.saturation:
                raise ValueError("amendment stages use --prefix only to select run names")
            run_stage(records, args.stage, args.prefix, {}, args.dry_run)
        else:
            names = climb_names(args.prefix, args.climb_prefix)
            prefix_stages = (*FIXED_STAGES, "cpucost") if args.command == "values" else FIXED_STAGES
            stage_prefixes = prefix_overrides(args.stage_prefix, prefix_stages, "stage")
            judgments = saturation_options(args.saturation)
            unknown = set(judgments) - set(names.values())
            if unknown:
                raise ValueError(f"unknown climbs in --saturation: {', '.join(sorted(unknown))}")
            if args.command == "run":
                run_stage(records, args.stage, args.prefix, judgments, args.dry_run, names,
                          stage_prefixes=stage_prefixes)
            else:
                result = values(records, args.prefix, judgments, args.lrt_tie_choice, names,
                                stage_prefixes=stage_prefixes)
                print(json.dumps(result, indent=2, default=float))
    except (OSError, ValueError, InvalidOperation, KeyError, subprocess.SubprocessError) as error:
        parser.exit(1, f"pb24: {error}\n")
    except KeyboardInterrupt:
        return 130
    return 0


if __name__ == "__main__":
    parsed = parse_args()
    args = parsed[1]
    if args.command in ("run", "climb") and not args.dry_run:
        lablock.hold("pb24")
    sys.exit(main(parsed))
