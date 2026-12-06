#!/usr/bin/env python3
"""Plan, run and score the PB-51 LRT idle-decay inclusion check.

PF4 measures worker1's fraction of proxy assignments in the 30 seconds
starting at fault_cleared, including both endpoints. Every seed must have
an lrt-decay share of at least 10% and an lrt share below 10%.

PF6 uses the measured successful requests' k6 P95 in milliseconds. For each
seed, delta = P95(lrt-decay) - P95(lrt) and T = max(0.05 * P95(lrt), 0.1 ms).
Following PB-50 X-5, the check passes when median(delta - T) <= 0 across all
five paired seeds. A faster variant passes this one-sided latency check.
"""
import argparse
import json
import os
import random
import re
import shlex
import statistics
from decimal import Decimal
from pathlib import Path
from unittest.mock import patch

import pb50
from pb50 import execute, fault_parameters, load_run, parse_time, valid_folder

SEEDS = {"pilot": range(301, 306), "evaluation": range(401, 406)}
POLICIES = ("lrt-decay", "lrt")
SCENARIOS = ("pf4", "pf6")
RECOVERY_WINDOW = 30
MIN_SHARE = Decimal("0.10")


def faults_for(scenario, o, u):
    if scenario == "pf4":
        on, off = (f"{seconds:.3f}".rstrip("0").rstrip(".") for seconds in (5 + o, 25 + u))
        return f"worker1:{on}:{off}"
    return pb50.faults_for(scenario, o, u)


def plan(stage, prefix="pb51"):
    runs = []
    for seed in SEEDS[stage]:
        o, u = fault_parameters(seed)
        for scenario in SCENARIOS:
            policies = list(POLICIES)
            random.Random(f"{seed}:{scenario}").shuffle(policies)
            for policy in policies:
                setting = "decay" if policy == "lrt-decay" else "off"
                run = pb50.make_run(stage, scenario, policy, setting, seed, o, u, prefix=prefix)
                run["faults"] = faults_for(scenario, o, u)
                if scenario == "pf4":
                    run["worker_config"] = "config/pb51/worker-slowdown200.json"
                if setting == "decay":
                    run["settings_config"] = "config/pb51/proxy-decay.json"
                runs.append(run)
    return runs


def execute_run(command, env):
    pilot = shlex.split(os.environ.get("PILOT_COMMAND", "experiments/pilot.sh"))
    # PB-50 execute sets SCENARIO itself. Set the PB-51 label at the pilot entry point.
    args = ["env", f"SCENARIO=pb51-{command['scenario']}", *pilot]
    with patch.dict(os.environ, PILOT_COMMAND=shlex.join(args),
                    ASSIGNMENT_LOG="true" if command["scenario"] == "pf4" else "false"):
        return execute(command, env)


def run_stage(stage, root, results, prefix="pb51"):
    runs = plan(stage, prefix)
    # A match covering every run selects PB-50's run/retry/host-ready loop only.
    with patch.multiple(pb50, plan=lambda *_: runs, execute=execute_run):
        pb50.run_stage(stage, root, results, prefix, match=f"{prefix}-{stage}-")


def recovery_share(folder, events):
    clears = [event for event in events
              if event["event"] == "fault_cleared" and event.get("backend") == "worker1"]
    if len(clears) != 1:
        raise ValueError("expected one worker1 fault_cleared event")
    start = parse_time(clears[0]["time"])
    end = start + RECOVERY_WINDOW
    recovered = total = 0
    # Assignment records have a slog msg, so runrecord leaves them in services.log.
    with (folder / "services.log").open() as source:
        for line in source:
            _, sep, fields = line.partition("|")
            _, _, payload = fields.strip().partition(" ")
            if not sep or not payload.lstrip().startswith("{"):
                continue
            record = json.loads(payload)
            if record.get("msg") == "assignment":
                assigned_at = parse_time(record["assigned_at"])
                if start <= assigned_at <= end:
                    total += 1
                    recovered += record["backend"] == "worker1"
    if not total:
        raise ValueError("no proxy assignments in the PF4 recovery window")
    return Decimal(recovered) / total


def measured_p95(summary):
    raw = summary["metrics"]["measured_success_duration"]["p(95)"]
    if type(raw) not in (float, int):
        raise ValueError("measured P95 must be a number in milliseconds")
    p95 = Decimal(str(raw))
    if not p95.is_finite() or p95 < 0:
        raise ValueError("measured P95 must be finite and nonnegative")
    return p95


def scored_run(root, run, prefix):
    retry = pb50.run_id(run["stage"], run["scenario"], run["policy"], run["setting"],
                        run["seed"], retry="r1", prefix=prefix)
    for run_id in (run["id"], retry):
        folder = root / run_id
        if valid_folder(folder):
            data = load_run(folder)
            pb50.validate_run_env({**run, "id": run_id}, data["env"])
            if run["scenario"] == "pf4":
                return run_id, recovery_share(folder, data["events"])
            return run_id, measured_p95(data["summary"])
    raise ValueError(f"no valid run in {run['id']} or {retry}")


def score_stage(stage, root, results, prefix="pb51"):
    print(stage.upper())
    metrics = {}
    for run in plan(stage, prefix):
        try:
            run_id, value = scored_run(Path(root) / results, run, prefix)
        except (OSError, ValueError, KeyError, TypeError) as exc:
            print(f"{run['id']} unavailable ({exc})")
            continue
        metrics[run["scenario"], run["seed"], run["policy"]] = value
        metric = f"worker1 share={value.normalize():%}" if run["scenario"] == "pf4" else f"P95={value} ms"
        print(f"{run_id} {metric}")

    pf4_failures = []
    deltas, margins = [], []
    for seed in SEEDS[stage]:
        decay, baseline = (metrics.get(("pf4", seed, policy)) for policy in POLICIES)
        if decay is None or baseline is None:
            reason = "share unavailable"
        elif decay >= MIN_SHARE and baseline < MIN_SHARE:
            reason = None
        else:
            reason = "requires lrt-decay >= 10% and lrt < 10%"
        if reason:
            pf4_failures.append(seed)
        status = f"FAIL ({reason})" if reason else "PASS"
        print(f"PF4 seed {seed} {status}")

        decay, baseline = (metrics.get(("pf6", seed, policy)) for policy in POLICIES)
        if decay is None or baseline is None:
            print(f"PF6 seed {seed} P95 pair unavailable")
            continue
        delta = decay - baseline
        tolerance = max(Decimal("0.05") * baseline, Decimal("0.1"))
        deltas.append(delta)
        margins.append(delta - tolerance)
        print(f"PF6 seed {seed} lrt-decay={decay} ms lrt={baseline} ms "
              f"delta={delta} ms T={tolerance} ms")

    failures = []
    if pf4_failures:
        failures.append(f"criterion 2 failed for PF4 seeds {', '.join(map(str, pf4_failures))}")
    if len(margins) == len(SEEDS[stage]):
        median_margin = statistics.median(margins)
        print(f"PF6 median delta={statistics.median(deltas)} ms "
              f"median(delta - T)={median_margin} ms")
        if median_margin > 0:
            failures.append("criterion 3 failed because PF6 median(delta - T) exceeds zero")
    else:
        failures.append("criterion 3 lacks all five PF6 P95 pairs")

    if stage == "evaluation":
        print("Criterion 1 is covered by the Go tests.")
        print("DO NOT INCLUDE" if failures else "INCLUDE (2 and 3 hold)")
        for reason in failures:
            print(reason)


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("command", choices=("plan", "run", "score"))
    parser.add_argument("stage", choices=SEEDS)
    parser.add_argument("--prefix", default="pb51")
    parser.add_argument("--results", default="results/pilot",
                        help="results directory (pilot.sh supports results/pilot and results/raw)")
    args = parser.parse_args()
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]*", args.prefix):
        parser.error("--prefix must match [a-z0-9][a-z0-9-]*")

    try:
        if args.command == "plan":
            runs = plan(args.stage, args.prefix)
            for index, run in enumerate(runs, 1):
                print(f"{index}/{len(runs)} {run['id']} {run['faults']}".rstrip())
            print(f"total: {len(runs)} runs")
        elif args.command == "run":
            run_stage(args.stage, str(pb50.ROOT), args.results, args.prefix)
        else:
            score_stage(args.stage, pb50.ROOT, args.results, args.prefix)
    except (OSError, ValueError, RuntimeError) as exc:
        parser.exit(1, f"pb51: {exc}\n")


if __name__ == "__main__":
    main()
