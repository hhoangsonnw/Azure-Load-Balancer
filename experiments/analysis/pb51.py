#!/usr/bin/env python3
"""Plan, run and score the PB-51 LRT idle-decay inclusion check.

PF4 measures worker1's fraction of proxy assignments in the 30 seconds
starting at fault_cleared, including both endpoints. Every seed must have
an lrt-decay share of at least 10% and an lrt share below 10%.

PF6 uses the measured successful requests' k6 P95 in milliseconds. For each
seed, delta = P95(lrt-decay) - P95(lrt) and T = max(0.05 * P95(lrt), 0.1 ms).
The owner-approved reading (EV-171) requires median(delta - T) <= 0 across
all five paired seeds. The every-seed result is reported only.

Each stage requires one git_commit across all selected valid runs and one
config_hash per policy and scenario. PF4 and PF6 use different worker configs.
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

import lablock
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


def pf4_assignments(folder, events):
    worker1_events = [event for event in events if event.get("backend") == "worker1"]
    clears = [event for event in worker1_events if event["event"] == "fault_cleared"]
    if len(clears) != 1:
        raise ValueError("expected one worker1 fault_cleared event")
    start = parse_time(clears[0]["time"])
    end = start + RECOVERY_WINDOW
    injections = [event for event in worker1_events if event["event"] == "fault_injected"]
    fault_start = None
    if len(injections) == 1:
        try:
            fault_start = parse_time(injections[0]["time"])
        except (KeyError, TypeError, ValueError):
            pass  # The fault window is report-only.
    recovered = total = 0
    fault_worker1 = fault_total = 0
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
                elif fault_start is not None and fault_start <= assigned_at < start:
                    fault_total += 1
                    fault_worker1 += record.get("backend") == "worker1"
    fault = (f"{fault_worker1}/{fault_total}" if fault_start is not None and fault_start <= start
             else "unavailable")
    return recovered, total, fault


def measured_duration(summary, stat, label):
    raw = summary["metrics"]["measured_success_duration"][stat]
    if type(raw) not in (float, int):
        raise ValueError(f"measured {label} must be a number in milliseconds")
    value = Decimal(str(raw))
    if not value.is_finite() or value < 0:
        raise ValueError(f"measured {label} must be finite and nonnegative")
    return value


def reported_duration(summary, stat, label):
    try:
        return f"{measured_duration(summary, stat, label)} ms"
    except (KeyError, TypeError, ValueError):
        return "unavailable"


def load_valid_run(root, run, prefix):
    retry = pb50.run_id(run["stage"], run["scenario"], run["policy"], run["setting"],
                        run["seed"], retry="r1", prefix=prefix)
    for run_id in (run["id"], retry):
        folder = root / run_id
        if valid_folder(folder):
            return run_id, folder, load_run(folder)
    raise ValueError(f"no valid run in {run['id']} or {retry}")


def score_stage(stage, root, results, prefix="pb51"):
    print(stage.upper())
    metrics = {}
    summaries = {}
    commits = {policy: set() for policy in POLICIES}
    hashes = {(policy, scenario): set() for policy in POLICIES for scenario in SCENARIOS}
    identity_failures = []
    for run in plan(stage, prefix):
        run_id = run["id"]
        scenario, seed, policy = run["scenario"], run["seed"], run["policy"]
        try:
            run_id, folder, data = load_valid_run(Path(root) / results, run, prefix)
            env = data["env"]
            pb50.validate_run_env({**run, "id": run_id}, env)
            for field, values in (("git_commit", commits[policy]), ("config_hash", hashes[policy, scenario])):
                value = env.get(field)
                if isinstance(value, str) and value:
                    values.add(value)
                else:
                    identity_failures.append(f"{run_id} missing {field}")
            if scenario == "pf4":
                recovered, total, fault = pf4_assignments(folder, data["events"])
                dropped = data["checks"].get("dropped_share")
                dropped_share = (f"dropped share={Decimal(str(dropped)).normalize():%}"
                                 if type(dropped) in (float, int) and 0 <= dropped <= 1
                                 else "dropped share unavailable")
                print(f"PF4 {run_id} recovery worker1 assignments={recovered}/{total} "
                      f"fault worker1 assignments={fault} {dropped_share}")
                if not total:
                    raise ValueError("no proxy assignments in the PF4 recovery window")
                value = Decimal(recovered) / total
                print(f"{run_id} worker1 share={value.normalize():%}")
            else:
                summary = data["summary"]
                summaries[seed, policy] = summary
                value = measured_duration(summary, "p(95)", "P95")
                print(f"{run_id} P95={value} ms")
        except (OSError, ValueError, KeyError, TypeError) as exc:
            print(f"{run_id} unavailable ({exc})")
            continue
        metrics[scenario, seed, policy] = value

    stage_commits = set().union(*commits.values())
    if len(stage_commits) > 1:
        identity_failures.append("git_commit differs across the stage")
    for policy, values in commits.items():
        print(f"{policy} git_commit={', '.join(sorted(values)) or 'unavailable'}")
        for scenario in SCENARIOS:
            values = hashes[policy, scenario]
            print(f"{policy} {scenario.upper()} config_hash={', '.join(sorted(values)) or 'unavailable'}")
            if len(values) > 1:
                identity_failures.append(f"config_hash differs for {policy} {scenario.upper()}")

    pf4_failures = []
    deltas, margins = [], []
    outside_t = set(SEEDS[stage])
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

        for stat, label in (("p(99)", "P99"), ("avg", "mean")):
            values = " ".join(f"{policy}={reported_duration(summaries.get((seed, policy), {}), stat, label)}"
                              for policy in POLICIES)
            print(f"PF6 seed {seed} {label} {values}")
        decay, baseline = (metrics.get(("pf6", seed, policy)) for policy in POLICIES)
        if decay is None or baseline is None:
            print(f"PF6 seed {seed} P95 pair unavailable")
            continue
        delta = decay - baseline
        tolerance = max(Decimal("0.05") * baseline, Decimal("0.1"))
        deltas.append(delta)
        margins.append(delta - tolerance)
        if delta <= tolerance:
            outside_t.remove(seed)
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
        failures.extend(identity_failures)
        if failures:
            print("DO NOT INCLUDE")
            for reason in failures:
                print(reason)
        else:
            commit, = stage_commits
            print("CRITERIA 2 AND 3 HOLD: include only if go test ./internal/router/... "
                  f"-run 'TestLRTLimitation|TestLRTVariant' passes at commit {commit[:7]}")
    else:
        for reason in identity_failures:
            print(f"WARNING: {reason}")

    seeds = ", ".join(map(str, sorted(outside_t or SEEDS[stage])))
    print(f"PF6 every seed within T: {'no' if outside_t else 'yes'} (seeds {seeds})")


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("command", choices=("plan", "run", "score"))
    parser.add_argument("stage", choices=SEEDS)
    parser.add_argument("--prefix", default="pb51")
    parser.add_argument("--results", default="results/pilot",
                        help="results directory (pilot.sh supports results/pilot and results/raw)")
    args = parser.parse_args()
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]*", args.prefix):
        parser.error("--prefix must match [a-z0-9][a-z0-9-]*")
    return parser, args


def main(parsed=None):
    parser, args = parse_args() if parsed is None else parsed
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
    parsed = parse_args()
    if parsed[1].command == "run":
        lablock.hold("pb51")
    main(parsed)
