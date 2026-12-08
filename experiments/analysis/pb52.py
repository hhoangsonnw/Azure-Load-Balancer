#!/usr/bin/env python3
"""Plan, run and score the PB-52 integrated passive-health pilot."""
import argparse
import hashlib
import json
import os
import random
import re
import shlex
import sys
import time
from collections import Counter, defaultdict
from pathlib import Path
from unittest.mock import patch

# The command's generated files belong under the results directory.
sys.dont_write_bytecode = True
import lablock
import pb50

STAGE = "integrated"
SEED = 501
SETTING = "f5-c2000"
POLICIES = ("rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay")
BURSTS = ("pf3a", *pb50.BURSTS)
SCENARIOS = ("pf1", "pf2", *BURSTS, "pf6")
DECAY_CONFIG = "config/pb52/proxy-decay-f5-c2000.json"
NOT_PASSED = "NOT PASSED: results reported, nothing frozen, the owner decides"


def plan(stage, prefix="pb52"):
    if stage != STAGE:
        raise ValueError(f"stage must be {STAGE}")
    o, u = pb50.fault_parameters(SEED)
    runs = []
    for scenario in SCENARIOS:
        policies = [policy for policy in POLICIES if policy != "lrt" or scenario not in BURSTS]
        random.Random(f"{SEED}:{scenario}").shuffle(policies)
        for policy in policies:
            run = pb50.make_run(stage, scenario, policy, SETTING, SEED, o, u, prefix=prefix)
            if policy == "lrt-decay":
                run["settings_config"] = DECAY_CONFIG
            runs.append(run)
    return runs


def attempt(run, retry, exposure):
    name, _, _ = run["id"].rsplit("-", 2)
    return dict(run, id=f"{name}-{retry}-{exposure}", retry=retry, exposure=exposure)


def driver_log(folder):
    return folder.with_name(folder.name + ".driver.log")


def read_attempt(run, folder):
    """Read any archived attempt, keeping partial output visible in the score."""
    if not folder.exists() and not driver_log(folder).exists():
        return None, None
    recorded = folder.is_dir()
    if folder.exists() and not recorded:
        raise ValueError(f"expected a run directory at {folder}")

    checks_file = folder / "checks.json"
    checks = json.loads(checks_file.read_text()) if checks_file.is_file() else {}
    if not isinstance(checks, dict):
        raise ValueError(f"{run['id']} checks.json must be an object")
    valid = checks.get("run_valid") is True
    event_file = (folder / "events.jsonl").is_file()
    env_file = folder / "env.json"
    try:
        env = json.loads(env_file.read_text()) if env_file.is_file() else {}
        if not isinstance(env, dict):
            raise ValueError("env.json must be an object")
    except (OSError, ValueError) as exc:
        if valid:
            raise ValueError(f"{run['id']} has invalid env.json: {exc}") from exc
        env = {}
    if valid:
        pb50.validate_run_env(run, env)
        load = env["load"]
        expected = {"target": "http://proxy:8080", "weak": "none"}
        mismatches = [f"{key}={load.get(key)!r} (planned {value!r})"
                      for key, value in expected.items() if load.get(key) != value]
        if mismatches:
            raise ValueError(f"run {run['id']} env.json load mismatch: " + "; ".join(mismatches))
        for key in ("git_commit", "config_hash"):
            value = env.get(key)
            if value is None:
                raise ValueError(f"{run['id']} env.json missing {key}")
            if not isinstance(value, str) or not value.strip():
                raise ValueError(f"{run['id']} env.json has invalid {key}")

    evidence = {"run_id": run["id"], "folder": recorded, "valid": valid, "event_file": event_file,
                "exposed": None, "ejections": None, "git_commit": env.get("git_commit"),
                "config_hash": env.get("config_hash"), "rejections": []}
    if not event_file or not env_file.is_file() or not checks_file.is_file() or not (folder / "summary.json").is_file():
        return evidence, None

    try:
        data = pb50.load_run(folder)
        events = data["events"]
        evidence["ejections"] = sum(event["event"] == "ejected" for event in events)
        if not valid:
            return evidence, None
        evidence["exposed"] = pb50.exposed(run, events)
        metrics = pb50.metrics_for(run, data, {})
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as exc:
        if valid:
            raise ValueError(f"{run['id']} has invalid run data: {exc}") from exc
        return evidence, None
    evidence.update(attempts=metrics["attempts"], successes=metrics["successes"])
    return evidence, {"run": run, "events": events}


def run_stage(stage, root, results, prefix="pb52"):
    runs = plan(stage, prefix)
    env = {"root": root, "results": str(results)}
    pilot = shlex.split(os.environ.get("PILOT_COMMAND", "experiments/pilot.sh"))
    for index, run in enumerate(runs, 1):
        for exposure in ("x0", "x1"):
            for retry in ("r0", "r1"):
                command = attempt(run, retry, exposure)
                folder = Path(root) / results / command["id"]
                if not folder.exists() and not driver_log(folder).exists():
                    ready, reason = pb50.host_ready()
                    while not ready:
                        print(f"{index}/{len(runs)} {command['id']}: {reason}", flush=True)
                        time.sleep(5)
                        ready, reason = pb50.host_ready()
                    args = ["env", f"SCENARIO=pb52-{command['scenario']}", *pilot]
                    with patch.dict(os.environ, PILOT_COMMAND=shlex.join(args)):
                        pb50.execute(command, env)
                evidence, record = read_attempt(command, folder)
                if record is not None:
                    break
            else:
                first = attempt(run, "r0", exposure)["id"]
                raise RuntimeError(f"invalid runs {first} and {command['id']}; ask the owner")
            status = "valid and exposed" if evidence["exposed"] else "valid, not exposed"
            print(f"{index}/{len(runs)} {command['id']}: {status}", flush=True)
            if evidence["exposed"]:
                break


def compare_hashes(policies):
    # The run record stores the digest and input paths. ConfigHash in
    # internal/runrecord/identity.go hashes proxy and worker JSON; policy is a flag.
    observed = defaultdict(dict)
    for policy, data in policies.items():
        for scenario in data["scenarios"].values():
            paths = (data["proxy_config"], scenario["worker_config"])
            hashes = observed[paths].setdefault(policy, set())
            hashes.update(row["config_hash"] for row in scenario["attempts"] if row["valid"])

    groups = defaultdict(dict)
    mismatches = []
    for (proxy, worker), hashes in observed.items():
        hashes_by_policy = {policy: sorted(values) for policy, values in sorted(hashes.items())}
        distinct = set().union(*hashes_by_policy.values())
        if len(distinct) > 1:
            status = "different recorded hashes for the same config paths"
            mismatches.append(f"AC-49 configuration drift for {proxy} and {worker} ({status})")
        elif all(hashes_by_policy.values()):
            status = "same recorded hash across applicable policies"
        else:
            status = "insufficient recorded hashes"
        groups[proxy][worker] = {"status": status, "config_hashes_by_policy": hashes_by_policy}
    return {
        "basis": "ConfigHash hashes the proxy and worker JSON. The policy flag is outside the hash.",
        "limit": "The run record provides input paths and a combined digest. "
                 "It provides no per-input digest for the exact bytes used at run time.",
        "by_worker_config": groups[policies["rr"]["proxy_config"]],
        "decay_by_worker_config": groups[DECAY_CONFIG],
        "mismatches": mismatches,
    }


def score_stage(stage, root, results, prefix="pb52"):
    directory = Path(root) / results
    scorepath = directory / f"{prefix}-{stage}-score.json"
    md = scorepath.with_suffix(".md")
    if scorepath.exists() or md.exists():
        raise FileExistsError(f"refusing to overwrite score files for {prefix}-{stage}")

    runs = plan(stage, prefix)
    candidates = {run["id"]: [attempt(run, retry, exposure)
                              for exposure in ("x0", "x1") for retry in ("r0", "r1")] for run in runs}
    expected_ids = {item["id"] for attempts in candidates.values() for item in attempts}
    unexpected = sorted(folder.name for folder in directory.glob(f"{prefix}-{stage}-*")
                        if folder.is_dir() and folder.name not in expected_ids)
    if unexpected:
        raise ValueError("unexpected run folders: " + ", ".join(unexpected))

    policies = {}
    commits = set()
    missing_events = []
    pf6_ejections = {}
    for policy in POLICIES:
        scenarios = {}
        records = []
        rows_by_id = {}
        policy_runs = [run for run in runs if run["policy"] == policy]
        config = policy_runs[0]["settings_config"]
        hashes = set()
        for run in policy_runs:
            rows = []
            for command in candidates[run["id"]]:
                evidence, record = read_attempt(command, directory / command["id"])
                if evidence is None:
                    continue
                rows.append(evidence)
                rows_by_id[command["id"]] = evidence
                if evidence["folder"] and not evidence["event_file"]:
                    missing_events.append(command["id"])
                if evidence["valid"]:
                    commits.add(evidence["git_commit"])
                    hashes.add(evidence["config_hash"])
                if record is not None:
                    records.append(record)

            selected = rows[-1] if rows else {
                "run_id": run["id"], "valid": False, "exposed": None, "ejections": None}
            scenarios[run["scenario"]] = {
                **{name: selected[name] for name in ("run_id", "valid", "exposed", "ejections")},
                "status": ("missing" if not rows else "invalid" if not selected["valid"]
                           else "missing evidence" if selected["exposed"] is None
                           else "exposed" if selected["exposed"] else "not exposed"),
                "worker_config": run["worker_config"], "attempts": rows,
            }

        rejected, _ = pb50.rejected_settings(records, stage)
        rejections = rejected.get(SETTING, [])
        for finding in rejections:
            rows_by_id[finding["run_id"]]["rejections"].append(finding)
        for scenario in scenarios.values():
            scenario["rejections"] = [finding for row in scenario["attempts"]
                                      for finding in row["rejections"]]
        complete = all(row["status"] == "exposed" for row in scenarios.values())
        verdict = "fail" if rejections else "pass" if complete else "not shown"
        policies[policy] = {
            "verdict": verdict, "scenarios": scenarios, "rejections": rejections,
            "proxy_config": config,
            "proxy_config_sha256": hashlib.sha256((Path(root) / config).read_bytes()).hexdigest(),
            "config_hashes": sorted(hashes),
        }
        pf6_ejections[policy] = scenarios["pf6"]["ejections"]

    commits = sorted(commits)
    warning = (pb50.provenance_warning(commits) if commits
               else "Warning: no git_commit values were recorded for this stage")
    commit_mismatch = ("PB-52 requires exactly one git_commit across valid attempts"
                       if len(commits) != 1 else None)
    comparison = compare_hashes(policies)
    passed = (not commit_mismatch and not comparison["mismatches"]
              and all(p["verdict"] == "pass" for p in policies.values()))
    overall = "PASS" if passed else NOT_PASSED
    result = {"stage": stage, "prefix": prefix, "setting": SETTING, "overall": overall,
              "policies": policies, "pf6_ejections": pf6_ejections, "git_commits": commits,
              "git_commit_warning": warning, "git_commit_mismatch": commit_mismatch,
              "config_hash_comparison": comparison,
              "runs_without_events": sorted(missing_events), "runs_without_events_count": len(missing_events),
              "all_run_folders_have_events": not missing_events}

    directory.mkdir(parents=True, exist_ok=True)
    with scorepath.open("x") as output:
        json.dump(result, output, indent=2)
        output.write("\n")
    with md.open("x") as output:
        output.write(markdown(result))
    for policy, data in policies.items():
        print(f"{policy}: {data['verdict']}")
    print(f"Run folders without events.jsonl: {len(missing_events)}")
    if warning:
        print(warning)
    if commit_mismatch:
        print(commit_mismatch)
    for mismatch in comparison["mismatches"]:
        print(mismatch)
    print(overall)
    return result


def markdown(result):
    comparison = result["config_hash_comparison"]
    lines = [f"# PB-52 {result['stage']} score", "", result["overall"], ""]
    if result["git_commit_mismatch"]:
        lines += [result["git_commit_mismatch"], ""]
    for mismatch in comparison["mismatches"]:
        lines += [mismatch, ""]
    lines += ["## Policy verdicts", "",
              "| Policy | Verdict | PF6 ejections | Proxy config | Proxy SHA-256 | Recorded config_hash |",
              "|---|---|---:|---|---|---|"]
    for policy, data in result["policies"].items():
        ejections = result["pf6_ejections"][policy]
        count = "unavailable" if ejections is None else str(ejections)
        hashes = ", ".join(data["config_hashes"]) or "unavailable"
        lines.append(f"| {policy} | {data['verdict']} | {count} | `{data['proxy_config']}` "
                     f"| `{data['proxy_config_sha256']}` | {hashes} |")
    commits = ", ".join(result["git_commits"]) or "unavailable"
    missing = ", ".join(result["runs_without_events"]) or "none"
    lines += ["", f"Run folders without events.jsonl ({result['runs_without_events_count']}) — {missing}",
              f"Recorded git commits — {commits}"]
    if result["git_commit_warning"]:
        lines.append(result["git_commit_warning"])
    lines += ["", "## Configuration hash comparison", "", comparison["basis"], comparison["limit"], ""]
    for worker, group in comparison["by_worker_config"].items():
        lines.append(f"- `{worker}` — {group['status']}")
    lines += ["", "### lrt-decay configuration hashes", ""]
    for worker, group in comparison["decay_by_worker_config"].items():
        lines.append(f"- `{worker}` — {group['status']}")
    for policy, data in result["policies"].items():
        lines += ["", f"## {policy}", "",
                  "| Scenario | Run ID | Valid | Exposed | Ejections | X tests |",
                  "|---|---|---|---|---:|---|"]
        for name, scenario in data["scenarios"].items():
            for row in scenario["attempts"] or [scenario]:
                count = "unavailable" if row["ejections"] is None else row["ejections"]
                exposed = {None: "unavailable", True: "yes", False: "not exposed"}[row["exposed"]]
                rules = ", ".join(finding["rule"] for finding in row["rejections"]) or "—"
                lines.append(f"| {name.upper()} | `{row['run_id']}` | {row['valid']} "
                             f"| {exposed} | {count} | {rules} |")
        if data["rejections"]:
            lines.append("")
            for finding in data["rejections"]:
                event = json.dumps(finding["event"], sort_keys=True)
                lines.append(f"- {finding['rule']} in `{finding['run_id']}` — `{event}`")
    return "\n".join(lines) + "\n"


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("plan", "run", "score"))
    parser.add_argument("stage", choices=(STAGE,))
    parser.add_argument("--prefix", default="pb52")
    parser.add_argument("--results", default="results/pilot")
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
            for key in ("policy", "scenario"):
                counts = Counter(run[key] for run in runs)
                print(f"by {key}: " + ", ".join(f"{name}={count}" for name, count in counts.items()))
            print(f"total: {len(runs)} runs")
        elif args.command == "run":
            run_stage(args.stage, pb50.ROOT, args.results, args.prefix)
        else:
            score_stage(args.stage, pb50.ROOT, args.results, args.prefix)
    except (OSError, ValueError, RuntimeError) as exc:
        parser.exit(1, f"pb52: {exc}\n")


if __name__ == "__main__":
    parsed = parse_args()
    if parsed[1].command == "run":
        lablock.hold("pb52")
    main(parsed)
