"""Read-only report on PB-26 run folders (E03 spike, E04 mixed work): records, run order, settings, labels, counts and
the per-step table of every E03 run (AC-28, NFR-01, NFR-05).

It reads checks.json, env.json and summary.json of each run and nothing else. It never writes a file or starts a process.
Medians and paired differences are not computed here (PB-30).
"""
from collections import Counter
from pathlib import Path
import re
import sys

from pb25 import POLICIES
from pb25_report import FILES, LOAD_REASON, check_order, load, number, overloaded, parse_headline, ratio, settings

NAME = re.compile(r"(?P<scenario>e0[34])-(?P<rate>\d+)(?:-(?P<high>\d+))?-(?P<policy>[a-z].*)-b(?P<block>\d+)")
STEPS = (("low1", 0, 60), ("high", 60, 120), ("low2", 120, 180))  # seconds since `measure` starts, [start, end)
RAMP = 1  # seconds of every linear ramp between the low and the high rate


def parse_name(prefix, name):
    """Return {scenario, policy, block} for <prefix>-<scenario>-<rate>[-<high>]-<policy>-b<block>, or None."""
    match = name.startswith(prefix + "-") and NAME.fullmatch(name[len(prefix) + 1:])
    return match and dict(scenario=match["scenario"], policy=match["policy"], block=int(match["block"]))


def label(run):
    """The one label of an invalid run. `testbed limit` does not exist for E03 and E04."""
    if overloaded(run):
        return "measurement invalid"
    reasons = run["reasons"]
    if any(str(reason).startswith("dropped share exceeds 1%") for reason in reasons) \
            and all(LOAD_REASON.fullmatch(str(reason)) for reason in reasons):
        return "not sustained"
    return "other"


def planned_arrivals(low, high):
    """{step: arrivals the k6 stages of pilot.js plan in the window}: the rate integrated over the window, ramps included."""
    ramp = (low + high) / 2 * RAMP
    return {"low1": 60 * low, "high": ramp + 59 * high, "low2": ramp + 59 * low}


def collect(prefix, results, plan, problems):
    """Read every planned run of the blocks found on disk; return [run] in planned order."""
    folders = sorted(path for path in results.iterdir() if path.is_dir() and path.name.startswith(prefix + "-")) \
        if results.is_dir() else []
    if not folders:
        problems.append(f"no run folders for prefix {prefix}" + ("" if results.is_dir() else f" ({results} does not exist)"))
    found = {path.name: parse_name(prefix, path.name) for path in folders}
    for name in [name for name, parsed in found.items() if parsed is None]:
        problems.append(f"{name}: name does not parse, ignored")
    runs = []
    for name, env in plan(prefix, {parsed["block"] for parsed in found.values() if parsed}):
        run = dict(parse_name(prefix, name), prefix=prefix, name=name, checks=None, env=None, summary=None, reasons=[])
        if name not in found:
            problems.append(f"{name}: folder is missing")
        else:
            data = {file: load(results / name, file, problems) for file in FILES}
            run.update(checks=data["checks.json"], env=data["env.json"], summary=data["summary.json"])
            if run["checks"] is not None and not isinstance(run["checks"].get("run_valid"), bool):
                problems.append(f"{name}: checks.json run_valid is not true or false")
            reasons = (run["checks"] or {}).get("invalid_reasons") or []
            run["reasons"] = reasons if isinstance(reasons, list) else [reasons]
        runs.append(run)
    planned = {run["name"] for run in runs}
    for name in found:
        if found[name] and name not in planned:
            problems.append(f"{name}: not a run of the plan, ignored")
    return runs


def step_rows(run, problems):
    """One row per step of an E03 run: counts and success percentiles from summary.json, derived dropped share."""
    metrics = (run["summary"] or {}).get("metrics")
    metrics = metrics if isinstance(metrics, dict) else {}
    load = (run["env"] or {}).get("load")
    load = load if isinstance(load, dict) else {}
    low, high = number(load.get("rate_per_s")), number(load.get("high_rate_per_s"))
    planned = planned_arrivals(low, high) if low is not None and high is not None else {}
    if run["env"] is not None and not planned:
        problems.append(f"{run['name']}: env.json has no rate_per_s and high_rate_per_s")
    rows = []
    for step, _, _ in STEPS:
        def metric(name):
            value = metrics.get(f"{name}{{step:{step}}}")
            return value if isinstance(value, dict) else {}
        attempts, successes = number(metric("step_attempts").get("count")), number(metric("step_successes").get("count"))
        if run["summary"] is not None and attempts is None:
            problems.append(f"{run['name']}: summary.json has no step_attempts{{step:{step}}}")
        successes = 0 if successes is None and attempts is not None else successes  # no success: k6 reports no count
        failures = attempts - successes if attempts is not None and successes is not None else None
        share = (planned[step] - attempts) / planned[step] if attempts is not None and step in planned else None
        rows.append(dict(step=step, attempts=attempts, successes=successes, failures=failures, share=share,
                         **{p: number(metric("step_success_duration").get(f"p({p[1:]})")) for p in ("p50", "p95", "p99")}))
    return rows


def cell(value, text="{:g}"):
    return "n/a" if value is None else text.format(value)


def main(args, plan, results):
    """args: prefix, headline. plan: pb26.plan. results: Path of the run folders. Returns the exit status."""
    try:
        return report(args.prefix, args.headline, plan, Path(results))
    except (OSError, ValueError) as error:
        print(f"pb26: {error}", file=sys.stderr)
        return 1


def report(prefixes, headline, plan, results):
    selection = parse_headline(headline, prefixes)
    problems, runs = [], []
    for prefix in prefixes:
        runs += collect(prefix, results, plan, problems)
    for prefix, block in sorted(selection):
        if not any(run["prefix"] == prefix and run["block"] == block for run in runs):
            problems.append(f"headline block {block} of prefix {prefix} has no run folders")
    tables = {run["name"]: step_rows(run, problems) for run in runs if run["scenario"] == "e03" and run["checks"] is not None}
    print("RECORDS")
    print("\n".join(problems) if problems else "OK: every run has checks.json, env.json and summary.json")
    print("\nORDER")
    # One group per (prefix, block) holds E03 and then E04, so the check also proves E03 ran before E04.
    mismatches = check_order([dict(run, rate="E03+E04") for run in runs if run["env"] is not None])
    print("\nSETTINGS")
    for prefix in prefixes:
        own = [run for run in runs if run["prefix"] == prefix]
        settings(prefix, own)
        for column in ("high_rate_per_s", "seed"):
            found = Counter((run["env"].get("load") or {}).get(column) for run in own if run["env"] is not None)
            print(f"{prefix} {column}: {len(found)} distinct: " + ", ".join(f"{v} x{n}" for v, n in found.most_common()))

    counted = [run for run in runs if run["checks"] is not None]
    invalid = [run for run in counted if run["checks"].get("run_valid") is not True]
    for run in invalid:
        run["label"] = label(run)

    print("\nLABELS")
    for run in invalid:
        print(f"{run['name']}: {run['label']}")
    print("\nCOUNTS")
    for key in sorted({(run["prefix"], run["scenario"]) for run in counted}):
        group = [run for run in counted if (run["prefix"], run["scenario"]) == key]
        policies = " ".join(f"{p} {ratio([r for r in group if r['policy'] == p])}"
                            for p in dict.fromkeys(run["policy"] for run in group))
        labels = Counter(run["label"] for run in group if "label" in run)
        print(f"{key[0]} {key[1]}: {ratio(group)} valid; {policies}; labels: "
              f"{', '.join(f'{name} {count}' for name, count in sorted(labels.items())) or 'none'}")
    if selection:
        chosen = [run for run in counted if (run["prefix"], run["block"]) in selection]
        blocks = {prefix: ",".join(str(block) for p, block in sorted(selection) if p == prefix) for prefix in prefixes}
        print("\nHEADLINE " + " ".join(f"{prefix}:{found}" for prefix, found in blocks.items() if found))
        for scenario in sorted({run["scenario"] for run in chosen}):
            at = [run for run in chosen if run["scenario"] == scenario]
            print(f"{scenario}: {ratio(at)} valid; " + " ".join(
                f"{p} {ratio([r for r in at if r['policy'] == p])}" for p in POLICIES if any(r["policy"] == p for r in at)))
    print("\nINVALID")
    for run in invalid:
        checks = run["checks"]
        dropped = number(checks.get("dropped_share"))
        peak = number(checks.get("generator_cpu_peak_pct"))
        print(f"{run['name']} | {run['label']} | dropped {'n/a' if dropped is None else f'{dropped * 100:.2f}%'}"
              f" | generator CPU peak {'n/a' if peak is None else f'{peak:g}%'} | {'; '.join(map(str, run['reasons'])) or 'no reasons'}")
    print("\nSTEPS (E03; successes and failures are counts of requests that started in the window; the dropped share"
          " is DERIVED: (planned arrivals - attempts) / planned arrivals, planned from the stages of pilot.js)")
    for run in runs:
        for row in tables.get(run["name"], ()):
            print(f"{run['name']} | {'valid' if run['checks'].get('run_valid') is True else 'INVALID'} | {row['step']}"
                  f" | attempts {cell(row['attempts'])} | successes {cell(row['successes'])} | failures {cell(row['failures'])}"
                  f" | p50 {cell(row['p50'], '{:.2f}')} ms | p95 {cell(row['p95'], '{:.2f}')} ms | p99 {cell(row['p99'], '{:.2f}')} ms"
                  f" | derived dropped share {cell(row['share'] and row['share'] * 100, '{:+.2f}%')}")
    return 1 if problems or mismatches else 0
