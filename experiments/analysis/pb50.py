#!/usr/bin/env python3
"""Plan, run and score the PB-50 passive-health pilot using only the stdlib."""
import argparse
import hashlib
import json
import os
import random
import re
import shlex
import signal
import shutil
import statistics
import subprocess
import sys
import time
from collections import defaultdict
from datetime import datetime
from decimal import Decimal
from pathlib import Path

import lablock

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
SETTINGS = ["off"] + [f"f{f}-c{c}" for f in (2, 3, 5) for c in (2000, 5000, 10000)]
POLICIES = ("rr", "lr", "lrt")
BURSTS = ("pf3b2", "pf3b3", "pf3b5")
SCENARIOS = ("pf1", "pf2", "pf3a", *BURSTS, "pf5", "pf6")


def setting_config(setting):
    return "config/proxy.compose.json" if setting == "off" else f"config/pb50/proxy-{setting}.json"


def fault_parameters(seed):
    rng = random.Random(int(seed))
    return round(rng.uniform(0, 2), 3), round(rng.uniform(0, 10), 3)


def scenarios(stage):
    return SCENARIOS if stage == "selection" else SCENARIOS[:6] + ("pf6",)


def plan(stage, advanced=None, prefix="pb50"):
    if stage not in ("screening", "selection"):
        raise ValueError("stage must be screening or selection")
    settings = SETTINGS if stage == "screening" else ["off", *(advanced or [])]
    if stage == "selection" and (not 1 <= len(settings) - 1 <= 4 or len(set(settings)) != len(settings) or any(s not in SETTINGS for s in settings)):
        raise ValueError("selection requires one to four distinct advanced settings")
    seeds = (101,) if stage == "screening" else range(201, 206)
    result = []
    for seed in seeds:
        o, u = fault_parameters(seed)
        for scenario in scenarios(stage):
            pairs = [(policy, setting) for policy, count in scenario_policies(scenario) for setting in settings]
            if stage == "selection" and scenario == "pf6":
                pairs.extend((policy, "off", True) for policy in POLICIES)
            random.Random(f"{seed}:{scenario}").shuffle(pairs)
            for pair in pairs:
                policy, setting = pair[:2]
                aa = pair[2] if len(pair) == 3 else False
                result.append(make_run(stage, scenario, policy, setting, seed, o, u, aa=aa, prefix=prefix))
    return result


def scenario_policies(scenario):
    if scenario in ("pf3a", *BURSTS):
        return [(p, 1) for p in ("rr", "lr")]
    return [(p, 1) for p in POLICIES]


def run_id(stage, scenario, policy, setting, seed, aa=False, retry="r0", exposure="x0", prefix="pb50"):
    value = f"{prefix}-{stage}-{scenario}-{policy}-{setting}-s{seed}"
    if aa:
        value += "-aa"
    value += f"-{retry}-{exposure}"
    assert re.fullmatch(r"[a-z0-9][a-z0-9-]*", value)
    return value


def faults_for(scenario, o, u):
    fmt = lambda x: f"{x:.3f}".rstrip("0").rstrip(".")
    if scenario == "pf1": return "worker1:start:end"
    if scenario == "pf2":
        on = 5 + o
        return f"worker1:{fmt(on)}:{fmt(on + 30 + u)}"
    if scenario == "pf3a":
        return ",".join(f"worker1:{fmt(5 + o + 5*i)}:{fmt(6 + o + 5*i)}" for i in range(10))
    if scenario in BURSTS:
        return f"worker1:{fmt(5 + o)}:{fmt(6 + o)},worker1:{fmt(30 + o)}:{fmt(31 + o)}"
    if scenario == "pf5": return "worker1:start:end,worker2:start:end,worker3:start:end"
    return ""


def make_run(stage, scenario, policy, setting, seed, o, u, aa=False, retry="r0", exposure="x0", prefix="pb50"):
    burst = scenario in BURSTS or scenario == "pf3a"
    burst_size = 1 if scenario == "pf3a" else int(scenario[-1]) if scenario in BURSTS else None
    return {"id": run_id(stage, scenario, policy, setting, seed, aa, retry, exposure, prefix),
            "stage": stage, "scenario": scenario, "policy": policy, "setting": setting,
            "seed": seed, "o": o, "u": u, "aa": aa, "retry": retry, "exposure": exposure,
            "faults": faults_for(scenario, o, u), "min_success": 0 if scenario in ("pf1", "pf2", "pf5") else 10000,
            "worker_config": "config/worker.fault-sample.json" if scenario in ("pf1", "pf2", "pf5") else
                (f"config/pb50/worker-burst{burst_size}.json" if burst else "config/worker.json"),
            "settings_config": setting_config(setting)}


def parse_time(value):
    match=re.fullmatch(r"(.*T\d\d:\d\d:\d\d)(?:\.(\d+))?(Z|[+-]\d\d:\d\d)",value)
    if not match:raise ValueError(f"invalid RFC3339 event time: {value}")
    base=datetime.fromisoformat(match.group(1)+match.group(3).replace("Z","+00:00"))
    fraction=Decimal("0."+(match.group(2) or "0"))
    return Decimal(int(base.timestamp()))+fraction


def load_run(directory):
    directory = Path(directory)
    with (directory / "env.json").open() as f: env = json.load(f)
    with (directory / "checks.json").open() as f: checks = json.load(f)
    with (directory / "summary.json").open() as f: summary = json.load(f)
    events = []
    ejection_blocked = 0
    with (directory / "events.jsonl").open() as source:
        for line in source:
            if not line.strip():
                continue
            event = json.loads(line)
            if event["event"] == "ejection_blocked":
                ejection_blocked += 1
            else:
                events.append(event)
    return {"env": env, "checks": checks, "summary": summary, "events": events,
            "ejection_blocked_count": ejection_blocked}


def threshold(setting):
    return 0 if setting == "off" else int(setting[1:].split("-")[0])


def cooldown(setting):
    return 0 if setting == "off" else int(setting.split("c")[1])


def rejected_settings(records, stage):
    rejected = defaultdict(list)
    for rec in records:
        run, events = rec["run"], rec["events"]
        validate_burst_failures(run, events)
        setting = run["setting"]
        cause = lambda rule, ev: rejected[setting].append({"rule": rule, "run_id": run["id"], "event": ev})
        if run["scenario"] == "pf6":
            for e in events:
                if e["event"] == "ejected": cause("X-1", e); break
        if run["scenario"] == "pf3a":
            for injected, cleared, next_injected in fault_instances(events,"worker1"):
                start=parse_time(injected["time"]);end=parse_time(next_injected["time"]) if next_injected else Decimal("Infinity")
                failure_count=cleared.get("failed",0)
                instance_exposed=failure_count==1 or (failure_count>=threshold(setting) and any(e["event"]=="ejected" and e.get("backend")=="worker1" and start<=parse_time(e["time"])<end for e in events))
                if instance_exposed:
                    for e in events:
                        if e["event"]=="ejected" and e.get("backend")=="worker1" and start<=parse_time(e["time"])<end:cause("X-2",e);break
        active = set(); probes = set()
        for e in events:
            b = e.get("backend")
            if e["event"] == "ejected":
                active.add(b)
                if len(active) > 1: cause("X-3", e); break
            elif e["event"] == "closed": active.discard(b)
            if e["event"] == "probe_start":
                if b in probes: cause("X-3", e); break
                probes.add(b)
            elif e["event"] == "probe_result": probes.discard(b)
        if run["scenario"] in ("pf2", *BURSTS):
            cleared = [e for e in events if e["event"] == "fault_cleared" and e.get("backend") == "worker1"]
            for c in cleared:
                end = parse_time(c["time"]) + 20
                if any(e.get("backend") == "worker1" and e["event"] == "ejected" and parse_time(e["time"]) <= end and
                       not any(x.get("backend") == "worker1" and x["event"] == "closed" and parse_time(e["time"]) <= parse_time(x["time"]) <= end for x in events)
                       for e in events):
                    cause("X-4", c); break
    if stage == "selection":
        # Paired PF6 P95 checks use each seed and policy; apply only when all A/A pairs pass.
        grouped = defaultdict(dict)
        for rec in records:
            run = rec["run"]
            if run["scenario"] == "pf6": grouped[(run["policy"], run["seed"])][run["setting"] + ("-aa" if run["aa"] else "")] = rec
        tol_by_pair, aa_ok = {}, True
        for (policy, seed), pair in grouped.items():
            off = pair.get("off")
            if not off: continue
            if off.get("p95") is None: continue
            base = Decimal(str(off["p95"]))
            tol = max(abs(base) * Decimal("0.05"), Decimal("0.1"))
            for key, value in pair.items():
                if key.endswith("-aa") and value.get("p95") is not None and abs(Decimal(str(value["p95"])) - base) >= tol: aa_ok = False
            tol_by_pair[(policy, seed)] = tol
        if aa_ok:
            all_settings = {r["run"]["setting"] for r in records if r["run"]["scenario"] == "pf6" and r["run"]["setting"] != "off"}
            for setting in all_settings:
                for policy in POLICIES:
                    deltas = []
                    for (candidate_policy, seed), pair in grouped.items():
                        if candidate_policy != policy: continue
                        off, val = pair.get("off"), pair.get(setting)
                        if off and val and off.get("p95") is not None and val.get("p95") is not None: deltas.append(Decimal(str(val["p95"])) - Decimal(str(off["p95"])) - tol_by_pair[(policy, seed)])
                    if deltas and statistics.median(deltas) > 0:
                        rejected[setting].append({"rule":"X-5", "run_id": next(r["run"]["id"] for r in records if r["run"]["scenario"]=="pf6" and r["run"]["policy"]==policy and r["run"]["setting"]==setting)})
        else:
            return rejected, "A/A pairs exceed tolerance; owner must decide"
    return rejected, None


def metrics_for(run, data, row):
    events = data["events"]
    s = data["summary"].get("metrics", {})
    def value(key):
        item = s.get(key)
        return item.get("count") if item and "count" in item else None
    attempts = value('http_reqs{scenario:measure}')
    successes = value('measured_successful_requests')
    p95=row.get("p95_ms")
    if getattr(p95,"value",None)=="unavailable":p95=None
    return {"attempts": attempts, "successes": successes,
            "F": 1 - successes / attempts if attempts is not None and successes is not None and attempts else None,
            "p95": p95,
            "events": events}


def exposed(run, events):
    validate_burst_failures(run, events)
    if run["scenario"] in ("pf1", "pf2", "pf5"):
        cleared=[e for e in events if e["event"]=="fault_cleared"]
        expected=3 if run["scenario"]=="pf5" else 1
        return len(cleared)==expected and all(e.get("received", 0)>=1 for e in cleared)
    if run["scenario"] not in ("pf3a", *BURSTS): return True
    n = 1 if run["scenario"] == "pf3a" else int(run["scenario"][-1])
    instances=fault_instances(events,"worker1")
    if len(instances)!=(10 if run["scenario"]=="pf3a" else 2):return False
    for injected, off, next_injected in instances:
        failed = off.get("failed", 0)
        start = parse_time(injected["time"])
        end = parse_time(next_injected["time"]) if next_injected else Decimal("Infinity")
        has_ejection=any(e["event"]=="ejected" and e.get("backend")=="worker1" and start<=parse_time(e["time"])<end for e in events)
        if failed == n or (failed >= threshold(run["setting"]) and has_ejection):
            continue
        return False
    return True


def validate_burst_failures(run, events):
    scenario = run.get("scenario")
    if scenario != "pf3a" and scenario not in BURSTS:
        return
    planned = 1 if scenario == "pf3a" else int(scenario[-1])
    for cleared in events:
        if cleared.get("event") != "fault_cleared" or cleared.get("backend") != "worker1":
            continue
        failed = cleared.get("failed", 0)
        if failed > planned:
            raise ValueError(f"burst fault exceeded planned size for {run.get('id', scenario)}: failed={failed}, planned={planned}")


def fault_instances(events, backend):
    injected=[e for e in events if e["event"]=="fault_injected" and e.get("backend")==backend]
    cleared=[e for e in events if e["event"]=="fault_cleared" and e.get("backend")==backend]
    return [(on,cleared[i],injected[i+1] if i+1<len(injected) else None) for i,on in enumerate(injected) if i<len(cleared)]


def score_values(records, stage):
    settings = sorted({r["run"]["setting"] for r in records}, key=lambda x:(-threshold(x), cooldown(x)))
    rejected, aa_reason = rejected_settings(records, stage)
    lrt_pf1_left_out = lrt_pf1_left_out_seeds(records)
    lrt_pf2_left_out = lrt_pf2_left_out_seeds(records)
    # Scoring requires every planned component; partial means hide missing runs.
    for setting in settings:
        setting_runs = [r["run"] for r in records if r["run"]["setting"] == setting]
        seeds = sorted({r["seed"] for r in setting_runs})
        for seed in seeds:
            for scenario in ("pf1", "pf2"):
                for policy, _ in scenario_policies(scenario):
                    matches = [r for r in records if r["run"]["setting"] == setting and r["run"]["seed"] == seed and
                               r["run"]["scenario"] == scenario and r["run"]["policy"] == policy]
                    if scenario == "pf2" and policy == "lrt" and seed in lrt_pf2_left_out:
                        continue
                    if scenario == "pf1" and policy == "lrt" and seed in lrt_pf1_left_out:
                        continue
                    if len(matches) != 1 or matches[0].get("F") is None:
                        raise ValueError(f"missing {scenario}/{policy} F value for {setting}/seed{seed}")
            for scenario in ("pf2", *BURSTS):
                for policy, _ in scenario_policies(scenario):
                    matches = [r for r in records if r["run"]["setting"] == setting and r["run"]["seed"] == seed and
                               r["run"]["scenario"] == scenario and r["run"]["policy"] == policy]
                    if scenario == "pf2" and policy == "lrt" and seed in lrt_pf2_left_out:
                        continue
                    expected_instances = 2 if scenario in BURSTS else 1
                    values = [e for r in matches for e in r["events"] if e["event"] == "fault_cleared" and e.get("backend") == "worker1"]
                    if len(matches) != 1 or len(values) != expected_instances:
                        raise ValueError(f"missing {scenario}/{policy} R instance for {setting}/seed{seed}")
        if stage == "selection":
            for seed in seeds:
                for policy, _ in scenario_policies("pf6"):
                    for pair_setting in dict.fromkeys(("off", setting)):
                        for aa in ((False, True) if pair_setting == "off" else (False,)):
                            matches = [r for r in records if r["run"]["setting"] == pair_setting and r["run"]["seed"] == seed and
                                       r["run"]["scenario"] == "pf6" and r["run"]["policy"] == policy and r["run"].get("aa", False) == aa]
                            if len(matches) != 1 or matches[0].get("p95") is None:
                                raise ValueError(f"missing X-5 {'A/A' if aa else 'off'} P95 for {pair_setting}/{policy}/seed{seed}")
    # F averages six persistent runs; R weights four scenario means equally.
    per = defaultdict(list)
    for r in records:
        run = r["run"]
        data = r
        if ((run["scenario"] == "pf2" and run["policy"] == "lrt" and run["seed"] in lrt_pf2_left_out) or
                (run["scenario"] == "pf1" and run["policy"] == "lrt" and run["seed"] in lrt_pf1_left_out)):
            continue
        if run["scenario"] in ("pf1", "pf2") and run["policy"] in POLICIES:
            per[(run["setting"], run["seed"], "F")].append(data["F"])
        if run["scenario"] in ("pf2", *BURSTS):
            cleared = [e for e in data["events"] if e["event"] == "fault_cleared" and e.get("backend") == "worker1"]
            values=[]
            for c in cleared:
                values.append(excluded_ready_fraction(data["events"],parse_time(c["time"])))
            if values: per[(run["setting"],run["seed"],run["scenario"],run["policy"])]=[statistics.mean(values)]
    rows={}
    for setting in settings:
        f_rep=[]; r_rep=[]; j_rep=[]
        seeds=sorted({r["run"]["seed"] for r in records if r["run"]["setting"]==setting})
        for seed in seeds:
            fvals=[x for key,vals in per.items() if len(key)==3 and key[0]==setting and key[1]==seed and key[2]=="F" for x in vals]
            f=statistics.mean(fvals) if fvals else None
            rvals=[]
            for scenario in ("pf2",*BURSTS):
                vals=[x for key,v in per.items() if len(key)==4 and key[0]==setting and key[1]==seed and key[2]==scenario for x in v]
                if vals:rvals.append(statistics.mean(vals))
            r=statistics.mean(rvals) if len(rvals)==4 else None
            if f is not None:f_rep.append(f)
            if r is not None:r_rep.append(r)
            if f is not None and r is not None:j_rep.append(.5*f/.001 + .5*r/.05)
        rows[setting]={"F":statistics.median(f_rep) if f_rep else None,"R":statistics.median(r_rep) if r_rep else None,
                       "J":statistics.median(j_rep) if j_rep else None,"J_min":min(j_rep) if j_rep else None,
                       "J_max":max(j_rep) if j_rep else None,"J_by_repetition":j_rep,"rejections":rejected.get(setting,[])}
    return rows, rejected, aa_reason


def lrt_pf2_left_out_seeds(records):
    """Seeds where any PF2/lrt setting received no requests during the fault."""
    return {r["run"]["seed"] for r in records if lrt_pf2_received_zero(r)}


def lrt_pf1_left_out_seeds(records):
    """Seeds where any PF1/lrt x0 run of record received no requests."""
    return {r["run"]["seed"] for r in records if lrt_pf1_received_zero(r)}


def lrt_pf1_received_zero(record):
    run = record["run"]
    return run.get("exposure", "x0") == "x0" and run["scenario"] == "pf1" and run["policy"] == "lrt" and any(
        e.get("event") == "fault_cleared" and e.get("received", 0) == 0 for e in record["events"])


def lrt_pf1_exposure_summary(records, x1_runs):
    left_out = lrt_pf1_left_out_seeds(records)
    groups = []
    for seed in sorted(left_out):
        runs = []
        for rec in sorted((r for r in records if r["run"]["scenario"] == "pf1" and
                           r["run"]["policy"] == "lrt" and r["run"]["seed"] == seed),
                          key=lambda r: r["run"]["setting"]):
            received = [e.get("received") for e in rec["events"] if e.get("event") == "fault_cleared"]
            runs.append({"setting": rec["run"]["setting"], "run_id": rec["run"]["id"],
                         "fault_cleared_received": received})
        unused = [item for item in x1_runs if item["seed"] == seed]
        groups.append({"scenario": "pf1", "policy": "lrt", "seed": seed,
                       "runs": runs, "x1_runs_not_used": unused})
    seeds = {r["run"]["seed"] for r in records if r["run"]["scenario"] == "pf1" and
             r["run"]["policy"] == "lrt"}
    return {"counted_seeds": len(seeds - left_out), "left_out_groups": groups}


def lrt_pf2_received_zero(record):
    run = record["run"]
    return run["scenario"] == "pf2" and run["policy"] == "lrt" and any(
        e.get("event") == "fault_cleared" and e.get("received", 0) == 0 for e in record["events"])


def lrt_pf5_received_zero(record):
    run = record["run"]
    return run["scenario"] == "pf5" and run["policy"] == "lrt" and any(
        e.get("event") == "fault_cleared" and e.get("received", 0) == 0 for e in record["events"])


def lrt_pf2_exposure_summary(records):
    left_out = lrt_pf2_left_out_seeds(records)
    groups = []
    for seed in sorted(left_out):
        runs = []
        for rec in sorted((r for r in records if r["run"]["scenario"] == "pf2" and
                           r["run"]["policy"] == "lrt" and r["run"]["seed"] == seed),
                          key=lambda r: r["run"]["setting"]):
            received = [e.get("received") for e in rec["events"] if e.get("event") == "fault_cleared"]
            runs.append({"setting": rec["run"]["setting"], "run_id": rec["run"]["id"], "fault_cleared_received": received})
        groups.append({"scenario": "pf2", "policy": "lrt", "seed": seed, "runs": runs})
    seeds = {r["run"]["seed"] for r in records if r["run"]["scenario"] == "pf2" and r["run"]["policy"] == "lrt"}
    return {"counted_seeds": len(seeds - left_out), "left_out_groups": groups}


def lrt_pf5_exposure_summary(records, x1_runs):
    left_out = {r["run"]["seed"] for r in records
                if lrt_pf5_received_zero(r) and not exposed(r["run"], r["events"])}
    groups = []
    for seed in sorted(left_out):
        runs = []
        for rec in sorted((r for r in records if r["run"]["scenario"] == "pf5" and
                           r["run"]["policy"] == "lrt" and r["run"]["seed"] == seed),
                          key=lambda r: r["run"]["setting"]):
            received = [e.get("received") for e in rec["events"] if e.get("event") == "fault_cleared"]
            runs.append({"setting": rec["run"]["setting"], "run_id": rec["run"]["id"],
                         "fault_cleared_received": received})
        unused = [item for item in x1_runs if item["seed"] == seed]
        groups.append({"scenario": "pf5", "policy": "lrt", "seed": seed,
                       "runs": runs, "x1_runs_not_used": unused})
    seeds = {r["run"]["seed"] for r in records if r["run"]["scenario"] == "pf5" and
             r["run"]["policy"] == "lrt"}
    return {"counted_seeds": len(seeds - left_out), "left_out_groups": groups}


def score_candidate_ids(run, prefix, repeated):
    exposure = "x1" if repeated else "x0"
    return [run_id(run["stage"], run["scenario"], run["policy"], run["setting"], run["seed"],
                   run["aa"], retry, exposure, prefix) for retry in ("r1", "r0")]


def merge_rejections(rows, rejected, extra_records, stage):
    extra, _ = rejected_settings(extra_records, stage)
    for setting, causes in extra.items():
        known = {(item["rule"], item["run_id"]) for item in rejected.get(setting, [])}
        rejected.setdefault(setting, []).extend(item for item in causes if (item["rule"], item["run_id"]) not in known)
    for setting, row in rows.items():
        row["rejections"] = rejected.get(setting, [])


def excluded_ready_fraction(events, start):
    end=start+Decimal(20); excluded=False; ready=False; cursor=start; overlap=Decimal(0)
    ordered=sorted(events,key=lambda e:parse_time(e["time"]))
    for event in ordered:
        backend=event.get("backend")
        at=parse_time(event["time"])
        if event["event"]=="readiness_changed" and backend=="worker1" and at <= start:
            ready=event.get("ready",False)
        if event["event"]=="ejected" and backend=="worker1" and at <= start:excluded=True
        if event["event"]=="closed" and backend=="worker1" and at <= start:excluded=False
    for event in ordered:
        at=parse_time(event["time"])
        if at < start:continue
        if at >= end:break
        if excluded and ready:overlap+=at-cursor
        cursor=at
        if event.get("backend")=="worker1":
            if event["event"]=="ejected":excluded=True
            elif event["event"]=="closed":excluded=False
            elif event["event"]=="readiness_changed":ready=event.get("ready",False)
    if excluded and ready:overlap+=end-cursor
    return float(min(Decimal(20),overlap)/Decimal(20))


def pareto(rows, rejected):
    eligible=[s for s,v in rows.items() if s != "off" and not rejected.get(s) and v["F"] is not None and v["R"] is not None]
    return [b for b in eligible if not any(a != b and rows[a]["F"] <= rows[b]["F"] and rows[a]["R"] <= rows[b]["R"] and
            (rows[a]["F"] < rows[b]["F"] or rows[a]["R"] < rows[b]["R"]) for a in eligible)]


def choose(stage, rows, rejected, aa_reason):
    viable=pareto(rows,rejected)
    order=lambda s:(-threshold(s),cooldown(s))
    if not viable:return {"choice":None,"reason":"no settings pass rejection and Pareto rules","advanced":[]}
    if stage=="screening":
        advanced=sorted(viable,key=lambda s:(rows[s]["J"],order(s)))[:4]
        return {"choice":None,"reason":None,"advanced":advanced}
    if aa_reason:return {"choice":None,"reason":aa_reason,"advanced":[]}
    best=min(viable,key=lambda s:(rows[s]["J"],order(s)))
    ties=[s for s in viable if len(rows[s]["J_by_repetition"]) == len(rows[best]["J_by_repetition"]) and
          all(a-b < .5 for a,b in zip(rows[s]["J_by_repetition"],rows[best]["J_by_repetition"]))]
    for s in viable:
        if s not in ties and sum(a<b for a,b in zip(rows[s]["J_by_repetition"],rows[best]["J_by_repetition"]))>=2:
            return {"choice":None,"reason":f"inconsistent: {s} beats {best} in at least two repetitions","advanced":[]}
    return {"choice":min(ties,key=order),"reason":None,"advanced":[]}


def host_ready():
    probe = os.environ.get("HOST_PROBE")
    if probe:
        result=subprocess.run(shlex.split(probe),capture_output=True,text=True)
        if result.returncode: return False,"host probe failed"
        try: state=json.loads(result.stdout)
        except ValueError:return False,"HOST_PROBE must print JSON with ac_power and load1"
        ac,load=state.get("ac_power") is True,float(state.get("load1",99))
    else:
        try: batt=subprocess.run(["pmset","-g","batt"],capture_output=True,text=True,check=True).stdout
        except (OSError,subprocess.CalledProcessError):return False,"pmset -g batt unavailable; waiting for AC Power"
        ac="AC Power" in batt
        try:load=os.getloadavg()[0]
        except OSError:return False,"1-minute load unavailable"
    return (True,"ready") if ac and load < 6 else (False,"waiting for AC Power" if not ac else f"waiting for 1-minute load below 6 (now {load:g})")


def wait_for_pilot(args, *, cwd, env, stdout=None, stderr=None):
    process = None
    received = []
    forwarded = []
    previous = {}

    def relay(signum):
        if process is not None and process.poll() is None and not forwarded:
            forwarded.append(signum)
            try:
                os.killpg(process.pid, signum)
            except ProcessLookupError:
                pass

    def forward(signum, frame):
        if not received:
            received.append(signum)
        relay(received[0])

    for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        previous[signum] = signal.signal(signum, forward)
    try:
        process = subprocess.Popen(args, cwd=cwd, env=env, stdout=stdout, stderr=stderr,
                                   start_new_session=True, pass_fds=lablock.pass_fds())
        if received:
            relay(received[0])
        while True:
            try:
                result = process.wait()
                break
            except InterruptedError:
                continue
        return result, received[0] if received else None
    finally:
        for signum, handler in previous.items():
            signal.signal(signum, handler)


def execute(command, env):
    pilot=os.environ.get("PILOT_COMMAND", "experiments/pilot.sh")
    args=shlex.split(pilot)+[command["id"]]
    child=dict(os.environ, RATE="2050", DURATION="70s", WARMUP="30s", VUS="50", MIX="light", TARGET="http://proxy:8080", WEAK="none",
               SCENARIO="pb50-"+command["scenario"], SEED=str(command["seed"]), POLICY=command["policy"], MIN_SUCCESS=str(command["min_success"]),
               FAULTS=command["faults"], PROXY_CONFIG=command["settings_config"], WORKER_CONFIG=command["worker_config"], RESULTS=env["results"])
    log=Path(env["root"])/env["results"]/command["id"]
    log.parent.mkdir(parents=True,exist_ok=True)
    if log.exists() or log.with_name(log.name+".driver.log").exists():
        raise FileExistsError(f"refusing to overwrite existing run folder or driver log for {command['id']}")
    with (log.parent/(command["id"]+".driver.log")).open("w") as output:
        result, interrupted = wait_for_pilot(args, cwd=env["root"], env=child, stdout=output,
                                             stderr=subprocess.STDOUT)
        if interrupted:
            raise InterruptedError(f"pilot interrupted by signal {interrupted}")
        return result


def run_stage(stage, root, results, prefix, match):
    scorepath=Path(root)/results/f"{prefix}-screening-score.json"
    advanced=None
    if stage=="selection":
        if not scorepath.exists():raise ValueError("selection requires screening score JSON")
        advanced=json.loads(scorepath.read_text()).get("advanced",[])
    runs=plan(stage,advanced,prefix)
    if match:runs=[x for x in runs if match in x["id"]]
    env={"root":root,"results":results}
    blocks=defaultdict(list)
    for command in runs:
        blocks[(command["scenario"],command["seed"])].append(command)
    total=len(runs); index=0; completed_records=[]
    for (scenario,seed), block in blocks.items():
        for planned in block:
            index+=1
            command=dict(planned)
            folder=Path(root)/results/command["id"]
            valid=folder.exists() and valid_folder(folder)
            driver_log=folder.with_name(folder.name+".driver.log")
            if not valid and not folder.exists() and not driver_log.exists():
                while True:
                    ok,why=host_ready()
                    if ok:break
                    print(f"{index}/{total} {command['id']}: {why}",flush=True);time.sleep(5)
                execute(command,env)
                valid=folder.exists() and valid_folder(folder)
            if not valid:
                retry=dict(command,id=run_id(stage,scenario,command["policy"],command["setting"],seed,command["aa"],"r1",command["exposure"],prefix))
                retry_folder=Path(root)/results/retry["id"]
                retry_log=retry_folder.with_name(retry_folder.name+".driver.log")
                if not retry_folder.exists() and not retry_log.exists():
                    ok,why=host_ready()
                    while not ok:print(f"waiting: {why}",flush=True);time.sleep(5);ok,why=host_ready()
                    execute(retry,env)
                require_retry_success(command["id"],retry["id"],valid_folder(retry_folder))
                command=retry
            print(f"{index}/{total} {command['id']}: valid",flush=True)
        if match:
            continue
        records=[]
        for planned in block:
            actual=dict(planned)
            retry_id=run_id(stage,scenario,actual["policy"],actual["setting"],seed,actual["aa"],"r1",actual["exposure"],prefix)
            if not valid_folder(Path(root)/results/actual["id"]) and valid_folder(Path(root)/results/retry_id):
                actual["id"]=retry_id
            folder=Path(root)/results/actual["id"]
            if valid_folder(folder):
                data=load_run(folder)
                records.append({"run":actual,"events":data["events"]})
        completed_records.extend(records)
        already_rejected,_=rejected_settings(completed_records,stage)
        rejected_names={s for s,causes in already_rejected.items() if any(c["rule"] in ("X-1","X-2","X-3","X-4") for c in causes)}
        block_targets=exposure_repeat_targets(records,rejected_names)
        for (target_scenario,policy,target_seed), target_runs in block_targets:
            replacements=[]
            for original in target_runs:
                repeat=dict(original)
                repeat["exposure"]="x1"
                repeat["id"]=run_id(stage,target_scenario,policy,original["setting"],target_seed,original["aa"],"r0","x1",prefix)
                folder=Path(root)/results/repeat["id"]
                driver_log=folder.with_name(folder.name+".driver.log")
                if not folder.exists() and not driver_log.exists():
                    while True:
                        ok,why=host_ready()
                        if ok:break
                        print(f"waiting: {why}",flush=True);time.sleep(5)
                    execute(repeat,env)
                if not valid_folder(folder):
                    retry=dict(repeat,id=run_id(stage,target_scenario,policy,original["setting"],target_seed,original["aa"],"r1","x1",prefix))
                    retry_folder=Path(root)/results/retry["id"]
                    if not retry_folder.exists() and not retry_folder.with_name(retry["id"]+".driver.log").exists():
                        while True:
                            ok,why=host_ready()
                            if ok:break
                            print(f"waiting: {why}",flush=True);time.sleep(5)
                        execute(retry,env)
                    require_retry_success(repeat["id"],retry["id"],valid_folder(retry_folder))
                    folder=retry_folder
                    repeat=retry
                data=load_run(folder)
                replacements.append({"run":repeat,"events":data["events"]})
            completed_records.extend(replacements)
            current_rejections,_=rejected_settings(completed_records,stage)
            current_rejected={s for s,causes in current_rejections.items() if any(c["rule"] in ("X-1","X-2","X-3","X-4") for c in causes)}
            failed=unrejected_insufficient(replacements,current_rejected)
            if failed:
                raise RuntimeError(f"insufficient exposure after -x1 repeat for {scenario}/{policy}/seed{seed}: {', '.join(failed)}")


def valid_folder(folder):
    try:return json.loads((folder/"checks.json").read_text()).get("run_valid") is True
    except (OSError,ValueError):return False


def require_retry_success(first_id, retry_id, valid):
    if not valid:
        raise RuntimeError(f"invalid runs {first_id} and {retry_id}")


def exposure_repeat_targets(records, rejected_settings):
    """Return blocks whose paired exposure is incomplete, unless already rejected."""
    blocks=defaultdict(list)
    for record in records:
        run=record["run"]
        if run.get("scenario") in ("pf1","pf2","pf5", "pf3a", *BURSTS):
            blocks[(run["scenario"],run["policy"],run["seed"])].append(record)
    targets=[]
    for key,block in blocks.items():
        if key[:2] == ("pf1", "lrt") and any(lrt_pf1_received_zero(r) for r in block):
            continue
        insufficient=[r for r in block if not lrt_pf2_received_zero(r) and
                      not lrt_pf1_received_zero(r) and
                      not lrt_pf5_received_zero(r) and not exposed(r["run"],r["events"])]
        if insufficient and not all(r["run"]["setting"] in rejected_settings for r in insufficient):
            targets.append((key,[r["run"] for r in block if not lrt_pf2_received_zero(r) and
                                 not lrt_pf1_received_zero(r) and
                                 not lrt_pf5_received_zero(r)]))
    return targets


def unrejected_insufficient(records, rejected_settings):
    return [r["run"]["id"] for r in records
            if not lrt_pf2_received_zero(r) and not lrt_pf1_received_zero(r) and not lrt_pf5_received_zero(r) and
            not exposed(r["run"], r["events"])
            and r["run"]["setting"] not in rejected_settings]


def score_stage(stage, root, results, prefix):
    scorepath=Path(root)/results/f"{prefix}-{stage}-score.json"
    if scorepath.exists() or scorepath.with_suffix(".md").exists():raise FileExistsError(f"refusing to overwrite score files for {prefix}-{stage}")
    records=[]
    csvpath=Path(root)/("results" if results == "results/raw" else results)/"runs.csv"
    if not csvpath.exists():raise ValueError(f"missing planned run table: {csvpath}")
    from runs import read_runs
    table={row["run_id"]:row for row in read_runs(csvpath)}
    advanced=None
    if stage=="selection":
        advanced=json.loads((Path(root)/results/f"{prefix}-screening-score.json").read_text()).get("advanced",[])
    expected=plan(stage,advanced,prefix)
    blocks_with_repeats=set()
    for run in expected:
        key=(run["scenario"],run["policy"],run["seed"])
        ids=[run_id(stage,run["scenario"],run["policy"],run["setting"],run["seed"],run["aa"],retry,"x1",prefix) for retry in ("r0","r1")]
        if any(candidate in table or (Path(root)/results/candidate).exists() for candidate in ids):blocks_with_repeats.add(key)
    rejection_records=[]
    pf1_lrt_x1_runs=[]
    pf5_lrt_x1_runs=[]
    for run in expected:
        retry0=run_id(stage,run["scenario"],run["policy"],run["setting"],run["seed"],run["aa"],"r0","x0",prefix)
        retry1=run_id(stage,run["scenario"],run["policy"],run["setting"],run["seed"],run["aa"],"r1","x0",prefix)
        repeat0=run_id(stage,run["scenario"],run["policy"],run["setting"],run["seed"],run["aa"],"r0","x1",prefix)
        repeat1=run_id(stage,run["scenario"],run["policy"],run["setting"],run["seed"],run["aa"],"r1","x1",prefix)
        original_candidates=[retry1,retry0,run["id"]]
        key=(run["scenario"],run["policy"],run["seed"])
        pf1_lrt = run["scenario"] == "pf1" and run["policy"] == "lrt"
        pf5_lrt = run["scenario"] == "pf5" and run["policy"] == "lrt"
        if pf1_lrt or pf5_lrt:
            for candidate in (retry0, retry1, repeat0, repeat1):
                folder=Path(root)/results/candidate
                exists=candidate in table or folder.exists()
                valid=candidate in table and valid_folder(folder)
                if candidate in (repeat0, repeat1) and exists:
                    item={"seed":run["seed"],"setting":run["setting"],"run_id":candidate,"valid":valid}
                    (pf1_lrt_x1_runs if pf1_lrt else pf5_lrt_x1_runs).append(item)
                if valid:
                    data=load_run(folder)
                    if data["checks"].get("run_valid") is True:
                        actual=dict(run,id=candidate,
                                    exposure="x1" if candidate in (repeat0, repeat1) else "x0",
                                    retry="r1" if "-r1-" in candidate else "r0")
                        rejection_records.append({"run":actual,**metrics_for(actual,data,table[candidate]),
                                                  "events":data["events"],"data":data})
            candidates=[retry0,retry1]
        elif key in blocks_with_repeats:
            for candidate in original_candidates:
                folder=Path(root)/results/candidate
                if candidate in table and valid_folder(folder):
                    data=load_run(folder)
                    if data["checks"].get("run_valid") is True:
                        actual=dict(run,id=candidate,exposure="x0",retry="r1" if "-r1-" in candidate else "r0")
                        rejection_records.append({"run":actual,**metrics_for(actual,data,table[candidate]),"events":data["events"],"data":data})
            candidates=score_candidate_ids(run,prefix,True)
        else:
            candidates=score_candidate_ids(run,prefix,False)
        valid_candidates=[]
        for candidate in candidates:
            folder=Path(root)/results/candidate
            if candidate in table and valid_folder(folder):
                data=load_run(folder)
                if data["checks"].get("run_valid") is True:
                    actual=dict(run,id=candidate,exposure="x1" if "-x1" in candidate else "x0",retry="r1" if "-r1-" in candidate else "r0")
                    metrics=metrics_for(actual,data,table[candidate])
                    rec={"run":actual,**metrics,"events":data["events"],"data":data}
                    valid_candidates.append(rec)
                    rejection_records.append(rec)
        if not valid_candidates:
            raise ValueError(f"missing planned scored run {run['id']} or a valid replacement")
        selected = valid_candidates[0]
        validate_run_env(run, selected["data"]["env"])
        records.append(selected)
    rows,rejected,aa_reason=score_values(records,stage)
    if rejection_records:merge_rejections(rows,rejected,rejection_records,stage)
    result=choose(stage,rows,rejected,aa_reason)
    lrt_pf2_summary=lrt_pf2_exposure_summary(records)
    lrt_pf1_summary=lrt_pf1_exposure_summary(records,pf1_lrt_x1_runs)
    lrt_pf5_summary=lrt_pf5_exposure_summary(records,pf5_lrt_x1_runs)
    provenance = score_provenance(records)
    commits = provenance["git_commits"]
    out={"stage":stage,"prefix":prefix,"settings":rows,"advanced":result["advanced"],"choice":result["choice"],"reason":result["reason"],"runs":[],"lrt_pf1_exposure":lrt_pf1_summary,"lrt_pf2_exposure":lrt_pf2_summary,"lrt_pf5_exposure":lrt_pf5_summary,"provenance":provenance}
    for record in records:out["runs"].append(report_run(record))
    scorepath.parent.mkdir(parents=True,exist_ok=True)
    # Exclusive create protects pilot evidence and scores from accidental replacement.
    with scorepath.open("x") as f:json.dump(out,f,indent=2);f.write("\n")
    md=scorepath.with_suffix(".md")
    with md.open("x") as f:
        f.write(f"# PB-50 {stage} score\n\n")
        f.write("| Setting | F | R | J | J range | Rejections |\n|---|---:|---:|---:|---:|---|\n")
        for setting,row in rows.items():f.write(f"| {setting} | {fmt(row['F'])} | {fmt(row['R'])} | {fmt(row['J'])} | {fmt(row['J_min'])}–{fmt(row['J_max'])} | {', '.join(x['rule']+' '+x['run_id'] for x in row['rejections']) or '—'} |\n")
        if stage=="screening":f.write("\nAdvanced: "+(", ".join(result["advanced"]) or "none")+"\n")
        else:f.write("\nChoice: "+str(result["choice"] or "none")+(" — "+result["reason"] if result["reason"] else "")+"\n")
        warning = provenance_warning(commits)
        if warning:
            f.write("\n" + warning + "\n")
        f.write(f"\nPF1/lrt counted seeds: {lrt_pf1_summary['counted_seeds']}\n")
        f.write("\nPF1/lrt groups left out of F:\n")
        if lrt_pf1_summary["left_out_groups"]:
            for group in lrt_pf1_summary["left_out_groups"]:
                runs=", ".join(f"{run['setting']}={run['fault_cleared_received']}" for run in group["runs"])
                x1=", ".join(f"{run['run_id']} ({'valid' if run['valid'] else 'invalid'})" for run in group["x1_runs_not_used"])
                f.write(f"- ({group['scenario']}, {group['policy']}, seed {group['seed']}): {runs}; x1 not used: {x1 or 'none'}\n")
        else:
            f.write("- none\n")
        f.write(f"\nPF2/lrt counted seeds: {lrt_pf2_summary['counted_seeds']}\n")
        f.write("\nPF2/lrt groups left out of F and R:\n")
        if lrt_pf2_summary["left_out_groups"]:
            for group in lrt_pf2_summary["left_out_groups"]:
                runs=", ".join(f"{run['setting']}={run['fault_cleared_received']}" for run in group["runs"])
                f.write(f"- ({group['scenario']}, {group['policy']}, seed {group['seed']}): {runs}\n")
        else:
            f.write("- none\n")
        f.write(f"\nPF5/lrt counted seeds: {lrt_pf5_summary['counted_seeds']}\n")
        f.write("\nPF5/lrt groups with insufficient exposure, scored from x0:\n")
        if lrt_pf5_summary["left_out_groups"]:
            for group in lrt_pf5_summary["left_out_groups"]:
                runs=", ".join(f"{run['setting']}={run['fault_cleared_received']}" for run in group["runs"])
                x1=", ".join(f"{run['run_id']} ({'valid' if run['valid'] else 'invalid'})" for run in group["x1_runs_not_used"])
                f.write(f"- ({group['scenario']}, {group['policy']}, seed {group['seed']}): {runs}; x1 not used: {x1 or 'none'}\n")
        else:
            f.write("- none\n")
    return out


def validate_run_env(planned, env):
    load = env.get("load", {}) if isinstance(env, dict) else {}
    if not isinstance(load, dict):
        load = {}
    expected = {"policy": planned["policy"], "seed": planned["seed"],
                "faults": planned["faults"], "proxy_config": planned["settings_config"],
                "worker_config": planned["worker_config"], "rate_per_s": 2050,
                "warmup": "30s", "duration": "70s", "vus": 50,
                "min_success": planned["min_success"], "mix": "light"}
    mismatches = [f"{key}={load.get(key)!r} (planned {value!r})"
                  for key, value in expected.items() if load.get(key) != value]
    if mismatches:
        raise ValueError(f"run {planned['id']} env.json load mismatch: " + "; ".join(mismatches))


def score_provenance(records):
    commits = sorted({record["data"]["env"].get("git_commit") for record in records})
    hashes_by_setting = defaultdict(set)
    for record in records:
        hashes_by_setting[record["run"]["setting"]].add(record["data"]["env"].get("config_hash"))
    return {"git_commits": commits,
            "config_hashes_by_setting": {setting: sorted(hashes)
                                         for setting, hashes in sorted(hashes_by_setting.items())}}


def provenance_warning(commits):
    if len(commits) <= 1:
        return ""
    return "Warning: selected runs contain multiple git_commit values: " + ", ".join(commits)


def fmt(value):return "unavailable" if value is None else f"{value:.6g}"


def report_run(rec):
    run=rec["run"]; events=rec["events"]
    faults=[]
    for e in events:
        if e["event"] in ("fault_injected","fault_cleared"):
            faults.append({k:e.get(k) for k in ("event","backend","requested_time","time","difference_ms","received","failed")})
    streak=[e.get("failures") for e in events if e["event"] in ("streak_reset","ejected")]
    unavailable=lambda value: "unavailable" if value is None else value
    report={"run_id":run["id"],"seed":run["seed"],"o":run["o"],"u":run["u"],"requested_observed_faults":faults,
            "received_failed":[{ "backend":e.get("backend"),"received":e.get("received"),"failed":e.get("failed")} for e in events if e["event"]=="fault_cleared"],
            "failure_run_lengths":streak,"exposed":exposed(run,events),"attempts":unavailable(rec["attempts"]),"successes":unavailable(rec["successes"]),"F":unavailable(rec["F"]),
            "p95":float(rec["p95"]) if rec["p95"] is not None else "unavailable"}
    if run["scenario"]=="pf5":
        metrics=rec["data"]["summary"].get("metrics",{})
        def count(name): return metrics.get(name,{}).get("count")
        dropped=count("dropped_iterations{scenario:measure}")
        measured=count("http_reqs{scenario:measure}")
        report["pf5"]={"scheduled_attempts_plus_dropped":rec["attempts"]+dropped if rec["attempts"] is not None and dropped is not None else "unavailable",
            "completed_iterations":measured if measured is not None else "unavailable","failures":rec["attempts"]-rec["successes"] if rec["attempts"] is not None and rec["successes"] is not None else "unavailable",
            "dropped":dropped if dropped is not None else "unavailable",
            "ejections":sum(e["event"]=="ejected" for e in events),
            "ejection_blocked":rec["data"].get("ejection_blocked_count", 0),
            "probe_results":{outcome:sum(e["event"]=="probe_result" and e.get("outcome")==outcome for e in events)
                             for outcome in sorted({e.get("outcome") for e in events if e["event"]=="probe_result"})},
            "fail_open_events":[e for e in events if e["event"] in ("fail_open_start","fail_open_end")],
            "backend_state_seconds":state_seconds(events)}
    return report


def state_seconds(events):
    starts=[parse_time(e["time"]) for e in events if e["event"]=="run_start"]
    ends=[parse_time(e["time"]) for e in events if e["event"]=="run_end"]
    if not starts or not ends:return {}
    begin,end=starts[0],ends[-1]; result={}
    for backend in ("worker1","worker2","worker3"):
        excluded=False; last=begin; excluded_s=0
        for e in events:
            if e.get("backend")!=backend or e["event"] not in ("ejected","closed"):continue
            now=min(end,max(begin,parse_time(e["time"])))
            if excluded:excluded_s+=max(0,now-last)
            excluded=e["event"]=="ejected";last=now
        if excluded:excluded_s+=max(0,end-last)
        result[backend]={"closed":float(max(0,end-begin-excluded_s)),"excluded":float(excluded_s)}
    return result


def parse_args():
    parser=argparse.ArgumentParser()
    parser.add_argument("command",choices=("plan","run","score"));parser.add_argument("stage",choices=("screening","selection"))
    parser.add_argument("--prefix",default="pb50");parser.add_argument("--results",default="results/pilot",choices=("results/pilot","results/raw"));parser.add_argument("--match")
    return parser.parse_args()


def main(args=None):
    args = parse_args() if args is None else args
    try:
        if args.command=="plan":
            advanced=None
            if args.stage=="selection":
                score=Path(args.results)/f"{args.prefix}-screening-score.json"
                if score.exists():advanced=json.loads(score.read_text()).get("advanced")
                elif os.environ.get("PB50_ADVANCED"):advanced=os.environ["PB50_ADVANCED"].split(",")
                else:advanced=SETTINGS[1:5]
            runs=plan(args.stage,advanced,args.prefix)
            for i,r in enumerate(runs,1):print(f"{i}/{len(runs)} {r['id']} {r['faults']}")
            print(f"total: {len(runs)} runs")
        elif args.command=="run":run_stage(args.stage,str(ROOT),args.results,args.prefix,args.match)
        else:score_stage(args.stage,str(ROOT),args.results,args.prefix)
    except (OSError,ValueError,RuntimeError) as exc:
        print(f"pb50: {exc}",file=sys.stderr);return 1
    return 0

if __name__ == "__main__":
    args = parse_args()
    if args.command == "run":
        lablock.hold("pb50")
    sys.exit(main(args))
