"""Read-only report on PB-25 run folders: records, run order, settings, labels, counts (AC-28, NFR-01, NFR-05).

It reads checks.json, env.json and summary.json of each run and nothing else. It never writes a file or starts a process.
"""
from collections import Counter
from datetime import datetime
import json
from pathlib import Path
import re
import sys

TESTBED_LIMIT_RATE = 12400  # at this rate even rr cannot be sustained on this host (amendment section E, EV-234)
# The only reasons internal/runrecord/record.go writes for a load problem (dropped share, generator CPU).
LOAD_REASON = re.compile(r"dropped share exceeds 1% \(\d+ dropped, \d+ attempts\)|generator CPU peak \S+% exceeds \d+%")
FILES = ("checks.json", "env.json", "summary.json")
NAME = re.compile(r"(?P<scenario>e\d+)-(?P<rate>\d+)-(?P<policy>.+)-b(?P<block>\d+)")


def parse_name(prefix, name):
    """Return {scenario, rate, policy, block} for <prefix>-<scenario>-<rate>-<policy>-b<block>, or None."""
    match = name.startswith(prefix + "-") and NAME.fullmatch(name[len(prefix) + 1:])
    if not match:
        return None
    return dict(scenario=match["scenario"], rate=int(match["rate"]), policy=match["policy"], block=int(match["block"]))


def parse_headline(values, prefixes):
    """['p1:1,2,3', 'p2:4'] -> [(prefix, block), ...]; the prefix must be one of the reported prefixes."""
    pairs = []
    for value in values or ():
        prefix, _, blocks = value.partition(":")
        if prefix not in prefixes or not re.fullmatch(r"\d+(,\d+)*", blocks):
            raise ValueError(f"--headline {value!r}: expected PREFIX:B[,B...] with PREFIX among {', '.join(prefixes)}")
        pairs += [(prefix, int(block)) for block in blocks.split(",")]
    return set(pairs)


def load(folder, file, problems):
    """The JSON object in folder/file, or None after adding a problem."""
    try:
        data = json.loads((folder / file).read_text())
    except FileNotFoundError:
        problems.append(f"{folder.name}: {file} is missing")
    except (OSError, ValueError) as error:  # ValueError covers bad JSON and bad UTF-8
        problems.append(f"{folder.name}: {file} cannot be read: {error}")
    else:
        if isinstance(data, dict):
            return data
        problems.append(f"{folder.name}: {file} is not a JSON object")
    return None


def number(value):
    return value if isinstance(value, (int, float)) and not isinstance(value, bool) else None


def overloaded(run):
    peak, limit = number(run["checks"].get("generator_cpu_peak_pct")), number(run["checks"].get("generator_cpu_limit_pct"))
    return peak is not None and limit is not None and peak > limit


def label(run, rr):
    """The one label of an invalid run, by the order of amendment section E."""
    if overloaded(run):
        return "measurement invalid"
    rr_invalid = rr is not None and rr["checks"].get("run_valid") is not True
    rr_overloaded = rr is not None and overloaded(rr)
    load_only = bool(run["reasons"]) and all(LOAD_REASON.fullmatch(str(reason)) for reason in run["reasons"])
    if run["rate"] == TESTBED_LIMIT_RATE and rr_invalid and not rr_overloaded:
        return "testbed limit" if load_only else "measurement invalid"
    if rr is None or rr_invalid:
        return "measurement invalid"
    if any(str(reason).startswith("dropped share exceeds 1%") for reason in run["reasons"]):
        return "not sustained" if load_only else "measurement invalid"
    return "other"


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
        parsed = parse_name(prefix, name)
        run = dict(parsed, prefix=prefix, name=name, checks=None, env=None)
        if name not in found:
            problems.append(f"{name}: folder is missing")
        else:
            data = {file: load(results / name, file, problems) for file in FILES}
            run.update(checks=data["checks.json"], env=data["env.json"])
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


def check_order(runs):
    """One line per (prefix, block, rate); returns the number of mismatches."""
    bad = 0
    groups = {}
    for run in runs:
        groups.setdefault((run["prefix"], run["block"], run["rate"]), []).append(run)
    for (prefix, block, rate), group in groups.items():
        planned, started = [], []
        for run in group:
            text = (run["env"] or {}).get("started_at")
            try:
                started.append((datetime.fromisoformat(text), len(planned), run["name"]))
                planned.append(run["name"])
            except (TypeError, ValueError):
                if run["env"] is not None:  # a missing env.json is already a RECORDS problem
                    print(f"{prefix} b{block} {rate}: MISMATCH {run['name']} started_at {text!r} is not ISO-8601")
                    bad += 1
        actual = [name for _, _, name in sorted(started)]
        tied = len({stamp for stamp, _, _ in started}) != len(started)  # the sort would fall back to the plan index
        if actual == planned and not tied:
            print(f"{prefix} b{block} {rate}: OK")
        else:
            print(f"{prefix} b{block} {rate}: MISMATCH\n  planned {' '.join(planned)}\n  actual  {' '.join(actual)}"
                  + ("\n  two runs have the same started_at" if tied else ""))
            bad += 1
    return bad


def show(settings):
    return ", ".join(f"{value} x{count}" for value, count in settings.most_common())


def settings(prefix, runs):
    columns = {
        "config_hash": lambda env: env.get("config_hash"),
        "git_commit": lambda env: env.get("git_commit"),
        "docker (ncpu, mem_total_bytes)": lambda env: tuple((env.get("docker") or {}).get(k) for k in ("ncpu", "mem_total_bytes")),
        "(vus, rate_per_s)": lambda env: tuple((env.get("load") or {}).get(k) for k in ("vus", "rate_per_s")),
        "proxy_config": lambda env: (env.get("load") or {}).get("proxy_config"),
    }
    for column, get in columns.items():
        found = Counter(get(run["env"]) for run in runs if run["env"] is not None)
        print(f"{prefix} {column}: {len(found)} distinct: {show(found)}")


def ratio(runs):
    return f"{sum(run['checks'].get('run_valid') is True for run in runs)}/{len(runs)}"


def main(args, plan, results):
    """args: prefix, headline. plan: pb25.plan. results: Path of the run folders. Returns the exit status."""
    try:
        return report(args.prefix, args.headline, plan, Path(results))
    except (OSError, ValueError) as error:
        print(f"pb25: {error}", file=sys.stderr)
        return 1


def report(prefixes, headline, plan, results):
    selection = parse_headline(headline, prefixes)
    problems, runs = [], []
    for prefix in prefixes:
        runs += collect(prefix, results, plan, problems)
    for prefix, block in sorted(selection):
        if not any(run["prefix"] == prefix and run["block"] == block for run in runs):
            problems.append(f"headline block {block} of prefix {prefix} has no run folders")
    print("RECORDS")
    print("\n".join(problems) if problems else "OK: every run has checks.json, env.json and summary.json")
    print("\nORDER")
    mismatches = check_order([run for run in runs if run["env"] is not None])
    print("\nSETTINGS")
    for prefix in prefixes:
        settings(prefix, [run for run in runs if run["prefix"] == prefix])

    counted = [run for run in runs if run["checks"] is not None]
    rr = {(run["prefix"], run["scenario"], run["rate"], run["block"]): run for run in counted if run["policy"] == "rr"}
    invalid = [run for run in counted if run["checks"].get("run_valid") is not True]
    for run in invalid:
        run["label"] = label(run, rr.get((run["prefix"], run["scenario"], run["rate"], run["block"])))

    print("\nLABELS")
    for run in invalid:
        print(f"{run['name']}: {run['label']}")
    print("\nCOUNTS")
    for key in sorted({(run["prefix"], run["scenario"], run["rate"]) for run in counted}):
        group = [run for run in counted if (run["prefix"], run["scenario"], run["rate"]) == key]
        policies = " ".join(f"{p} {ratio([r for r in group if r['policy'] == p])}"
                            for p in dict.fromkeys(run["policy"] for run in group))
        labels = Counter(run["label"] for run in group if "label" in run)
        print(f"{key[0]} {key[1]} {key[2]}: {ratio(group)} valid; {policies}; labels: "
              f"{', '.join(f'{name} {count}' for name, count in sorted(labels.items())) or 'none'}")
    if selection:
        chosen = [run for run in counted if (run["prefix"], run["block"]) in selection]
        blocks = {prefix: ",".join(str(block) for p, block in sorted(selection) if p == prefix) for prefix in prefixes}
        print("\nHEADLINE " + " ".join(f"{prefix}:{found}" for prefix, found in blocks.items() if found))
        from pb25 import POLICIES  # here, not at the top: pb25.py imports this module lazily
        rates = sorted({run["rate"] for run in chosen})
        print("per rate: " + " ".join(f"{rate} {ratio([r for r in chosen if r['rate'] == rate])}" for rate in rates))
        for rate in rates:
            at_rate = [run for run in chosen if run["rate"] == rate]
            print(f"rate {rate}: " + " ".join(f"{p} {ratio([r for r in at_rate if r['policy'] == p])}"
                                              for p in POLICIES if any(r["policy"] == p for r in at_rate)))
    print("\nINVALID")
    for run in invalid:
        checks = run["checks"]
        dropped = number(checks.get("dropped_share"))
        peak = number(checks.get("generator_cpu_peak_pct"))
        print(f"{run['name']} | {run['label']} | dropped {'n/a' if dropped is None else f'{dropped * 100:.2f}%'}"
              f" | generator CPU peak {'n/a' if peak is None else f'{peak:g}%'} | {'; '.join(map(str, run['reasons'])) or 'no reasons'}")
    return 1 if problems or mismatches else 0
