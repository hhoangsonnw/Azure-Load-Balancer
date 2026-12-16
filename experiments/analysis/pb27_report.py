"""Read-only report on PB-27 run folders (E05 unequal capacity, H1): records, run order, settings, labels, counts, the
ejections of every run and the paired HALB-minus-Least-Requests table (AC-29, NFR-01, NFR-28).

It reads checks.json, env.json, summary.json and events.jsonl of each run and nothing else. It never writes a file or
starts a process. It reports whatever the outcome is; it makes no claim about H1 beyond the stated criteria.
"""
from collections import Counter
import json
from pathlib import Path
import statistics
import sys

import pb26_report
from pb25_report import check_order, collect, load, number, ratio, settings

P95_PCT = -10  # H1 (blueprint section 07): HALB's median paired P95 at least 10% below Least Requests
SUCCESS_PP = 0.5  # H1: success rate within 0.5 percentage points
MIN_PAIRS = 5  # AC-29
CLASSES = ("cpu", "io", "light")


def planned(plan, results):
    """The plan of the primary runs, plus the matched passive-off runs of every block that has any such folder."""
    def make(prefix, blocks):
        runs = list(plan(prefix, blocks))
        off = plan(prefix, blocks, passive_off=True)
        present = {name.rsplit("-b", 1)[1] for name, _ in off if (results / name).is_dir()}
        return runs + [(name, env) for name, env in off if name.rsplit("-b", 1)[1] in present]
    return make


def events(folder, problems):
    """Counter of the event names in folder/events.jsonl; a missing file, a bad line or no run_start or run_end is a problem."""
    try:
        lines = (folder / "events.jsonl").read_text().splitlines()
    except FileNotFoundError:
        problems.append(f"{folder.name}: events.jsonl is missing")
        return None
    except (OSError, ValueError) as error:
        problems.append(f"{folder.name}: events.jsonl cannot be read: {error}")
        return None
    found = Counter()
    for number_, line in enumerate(lines, 1):
        try:
            event = json.loads(line)
            found[event["event"]] += 1
        except (ValueError, KeyError, TypeError):
            problems.append(f"{folder.name}: events.jsonl line {number_} is not an event")
    for name in ("run_start", "run_end"):
        if not found[name]:
            problems.append(f"{folder.name}: events.jsonl has no {name} event")
    return found


def metric(run, key, field):
    metrics = (run["summary"] or {}).get("metrics")
    item = metrics.get(key) if isinstance(metrics, dict) else None
    return number(item.get(field)) if isinstance(item, dict) else None


def success_rate(run):
    attempts, successes = metric(run, "http_reqs{scenario:measure}", "count"), metric(run, "measured_successful_requests", "count")
    return successes / attempts if attempts and successes is not None else None


def class_p95(run, cls):
    latency = (run["checks"] or {}).get("class_latency")
    item = latency.get(cls) if isinstance(latency, dict) else None
    return number(item.get("p95_ms")) if isinstance(item, dict) else None


def pairs(runs, policy, base):
    """[(prefix, block, halb run, lr run)] where both are valid; `policy` is "halb" or "halb-off" (base "lr" or "lr-off")."""
    index = {(run["prefix"], run["block"], run["policy"]): run for run in runs if run["checks"] is not None}
    found = []
    for (prefix, block, name), run in sorted(index.items()):
        other = index.get((prefix, block, base))
        if name == policy and other and run["checks"].get("run_valid") is True and other["checks"].get("run_valid") is True:
            found.append((prefix, block, run, other))
    return found


def percent(new, old):
    return None if new is None or not old else (new - old) / old * 100


def show(value, text="{:+.2f}"):
    return "n/a" if value is None else text.format(value)


def median(values):
    values = [value for value in values if value is not None]
    return statistics.median(values) if values else None


def h1(runs, suffix):
    """One H1 table: HALB against Least Requests, both with passive health on (suffix "") or both off ("-off")."""
    title = "passive health OFF (matched runs)" if suffix else "passive health ON (primary)"
    found = pairs(runs, "halb" + suffix, "lr" + suffix)
    print(f"\nH1 {title}: {len(found)} valid pairs (HALB and Least Requests both valid in the same block)")
    if not found and not suffix:
        print("no valid pair: nothing to compare")
    diffs, successes, per_class = [], [], {cls: [] for cls in CLASSES}
    for prefix, block, halb, lr in found:
        diff = percent(metric(halb, "measured_success_duration", "p(95)"), metric(lr, "measured_success_duration", "p(95)"))
        rates = [success_rate(halb), success_rate(lr)]
        delta = None if None in rates else (rates[0] - rates[1]) * 100
        diffs.append(diff)
        successes.append(delta)
        classes = {cls: percent(class_p95(halb, cls), class_p95(lr, cls)) for cls in CLASSES}
        for cls, value in classes.items():
            per_class[cls].append(value)
        print(f"{prefix} b{block}: P95 diff {show(diff)}% | success diff {show(delta, '{:+.3f}')} pp | " +
              " | ".join(f"{cls} P95 diff {show(value)}%" for cls, value in classes.items()))
    if not found:
        return
    low, rate = median(diffs), median(successes)
    worst = max((abs(value) for value in successes if value is not None), default=None)
    print(f"median paired P95 diff {show(low)}% (n {len(found)}, range {show(min((d for d in diffs if d is not None), default=None))}"
          f" to {show(max((d for d in diffs if d is not None), default=None))}); median success diff {show(rate, '{:+.3f}')} pp"
          f" (largest absolute {show(worst, '{:.3f}')} pp); per class median P95 diff: "
          + ", ".join(f"{cls} {show(median(values))}%" for cls, values in per_class.items()))
    print(f"criteria: {'' if suffix else f'n >= {MIN_PAIRS}: ' + ('yes' if len(found) >= MIN_PAIRS else 'NO') + '; '}median P95 diff <= {P95_PCT}%: "
          f"{'n/a' if low is None else 'yes' if low <= P95_PCT else 'NO'}; median success diff within {SUCCESS_PP} pp: "
          f"{'n/a' if rate is None else 'yes' if abs(rate) <= SUCCESS_PP else 'NO'}")


def report(prefixes, plan, results):
    if len(set(prefixes)) != len(prefixes):
        raise ValueError("a prefix is given twice: its runs would be counted twice")
    problems, runs = [], []
    for prefix in prefixes:
        runs += collect(prefix, results, planned(plan, results), problems)
    for run in runs:
        run["summary"] = load(results / run["name"], "summary.json", []) if run["env"] is not None else None
        run["events"] = events(results / run["name"], problems) if (results / run["name"]).is_dir() else None
    print("RECORDS")
    print("\n".join(problems) if problems else "OK: every run has checks.json, env.json, summary.json and events.jsonl")
    print("\nORDER")
    mismatches = check_order([run for run in runs if run["env"] is not None])
    print("\nSETTINGS")
    for prefix in prefixes:
        own = [run for run in runs if run["prefix"] == prefix]
        settings(prefix, own)
        for column in ("weak", "mix", "duration", "seed"):
            found = Counter((run["env"].get("load") or {}).get(column) for run in own if run["env"] is not None)
            print(f"{prefix} {column}: {len(found)} distinct: " + ", ".join(f"{v} x{n}" for v, n in found.most_common()))

    counted = [run for run in runs if run["checks"] is not None]
    invalid = [run for run in counted if run["checks"].get("run_valid") is not True]
    for run in invalid:
        run["label"] = pb26_report.label(run)
    print("\nLABELS")
    for run in invalid:
        print(f"{run['name']}: {run['label']}")
    print("\nCOUNTS")
    for prefix in prefixes:
        group = [run for run in counted if run["prefix"] == prefix]
        policies = " ".join(f"{p} {ratio([r for r in group if r['policy'] == p])}" for p in dict.fromkeys(r["policy"] for r in group))
        labels = Counter(run["label"] for run in group if "label" in run)
        print(f"{prefix} e05: {ratio(group)} valid; {policies}; labels: "
              f"{', '.join(f'{name} {count}' for name, count in sorted(labels.items())) or 'none'}")
    print("\nINVALID")
    for run in invalid:
        checks = run["checks"]
        dropped, peak = number(checks.get("dropped_share")), number(checks.get("generator_cpu_peak_pct"))
        print(f"{run['name']} | {run['label']} | dropped {'n/a' if dropped is None else f'{dropped * 100:.2f}%'}"
              f" | generator CPU peak {'n/a' if peak is None else f'{peak:g}%'} | {'; '.join(map(str, run['reasons'])) or 'no reasons'}")

    print("\nEJECTIONS (events.jsonl; `ejected` = a backend was ejected, `ejection_blocked` = the cap refused one)")
    for run in runs:
        if run["events"] is not None:
            print(f"{run['name']} | {'valid' if (run['checks'] or {}).get('run_valid') is True else 'INVALID'}"
                  f" | ejected {run['events']['ejected']} | ejection_blocked {run['events']['ejection_blocked']}")
    primary = [run for run in runs if run["events"] and run["policy"] in ("halb", "lr") and run["events"]["ejected"]]
    others = [run for run in runs if run["events"] and run["policy"] not in ("halb", "lr", "halb-off", "lr-off")
              and run["events"]["ejected"]]
    print(f"ejections in HALB or Least Requests primary runs: {len(primary)} run(s)"
          + (": matched passive-off runs are required (AC-29, EV-67); primary results stay with their interpretation qualified"
             if primary else ": matched passive-off runs are not required by AC-29"))
    print(f"ejections in the other policies' runs: {len(others)} run(s) (exploratory; AC-29 asks for matched runs for HALB and Least Requests only)")

    h1(runs, "")
    if any(run["policy"].endswith("-off") for run in runs):
        h1(runs, "-off")
    print("\nLIMITS: one concurrent capacity 29 for every worker, including the half-CPU one, so HALB's active-work term"
          " under-counts load on it (OQ-130, EV-227); the load is not lowered for any policy; `lrt` and `lrt-decay` share a"
          " config_hash; medians here are over the valid pairs only.")
    return 1 if problems or mismatches else 0


def main(args, plan, results):
    """args: prefix. plan: pb27.plan. results: Path of the run folders. Returns the exit status."""
    try:
        return report(args.prefix, plan, Path(results))
    except (OSError, ValueError) as error:
        print(f"pb27: {error}", file=sys.stderr)
        return 1
