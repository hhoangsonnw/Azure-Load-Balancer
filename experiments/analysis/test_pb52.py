"""Synthetic acceptance tests for the PB-52 integrated pilot."""
import contextlib
import hashlib
import io
import json
import os
import shlex
import tempfile
import unittest
from collections import Counter
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import patch

import pb50
import pb52

POLICIES = ("rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay")
COMMON = ("pf1", "pf2", "pf6")
BURSTS = ("pf3a", "pf3b2", "pf3b3", "pf3b5")
BASE = "config/pb50/proxy-f5-c2000.json"
DECAY = "config/pb52/proxy-decay-f5-c2000.json"


def event(kind, seconds, backend="worker1", **extra):
    start = datetime(2026, 1, 1, tzinfo=timezone.utc)
    return {"event": kind, "time": (start + timedelta(seconds=seconds)).isoformat(),
            "backend": backend, **extra}


def write_run(results, run, *, valid=True, underexposed=False, extra=(),
              commit="pilot-commit", event_file=True):
    folder = results / run["id"]
    folder.mkdir()
    load = {"policy": run["policy"], "seed": run["seed"], "faults": run["faults"],
            "proxy_config": run["settings_config"], "worker_config": run["worker_config"],
            "rate_per_s": 2050, "warmup": "30s", "duration": "70s", "vus": 50,
            "min_success": run["min_success"], "mix": "light",
            "target": "http://proxy:8080", "weak": "none"}
    config_hash = hashlib.sha256(
        f"{load['proxy_config']}:{load['worker_config']}".encode()
    ).hexdigest()
    for name, data in {
        "checks.json": {"run_valid": valid},
        "summary.json": {"metrics": {}},
        "env.json": {"load": load, "git_commit": commit, "config_hash": config_hash},
    }.items():
        (folder / name).write_text(json.dumps(data))

    if event_file:
        scenario = run["scenario"]
        events = list(extra)
        for fault in filter(None, run["faults"].split(",")):
            _, on, off = fault.split(":")
            failed = int(scenario[-1]) if scenario in BURSTS[1:] else 1
            if underexposed:
                failed = 0
            events.extend((
                event("fault_injected", 0 if on == "start" else float(on)),
                event("fault_cleared", 70 if off == "end" else float(off),
                      received=failed, failed=failed),
            ))
        events.sort(key=lambda entry: entry["time"])
        (folder / "events.jsonl").write_text("".join(json.dumps(e) + "\n" for e in events))
    return folder


class PB52PlanTests(unittest.TestCase):
    def test_exact_matrix_and_deterministic_pairing(self):
        runs = pb52.plan("integrated")
        self.assertEqual(runs, pb52.plan("integrated"))
        self.assertEqual(len({run["id"] for run in runs}), 45)
        expected = {(policy, scenario) for policy in POLICIES
                    for scenario in (COMMON if policy == "lrt" else COMMON + BURSTS)}
        self.assertEqual(Counter((r["policy"], r["scenario"]) for r in runs),
                         Counter(expected))
        o, u = pb50.fault_parameters(501)
        for run in runs:
            with self.subTest(run=run["id"]):
                self.assertEqual((run["seed"], run["o"], run["u"]), (501, o, u))
                self.assertEqual(run["faults"], pb50.faults_for(run["scenario"], o, u))
                self.assertEqual(run["setting"], "f5-c2000")
                self.assertEqual(run["settings_config"], DECAY if run["policy"] == "lrt-decay" else BASE)
                scenario = run["scenario"]
                worker = {"pf1": "config/worker.fault-sample.json",
                          "pf2": "config/worker.fault-sample.json",
                          "pf6": "config/worker.json",
                          "pf3a": "config/pb50/worker-burst1.json"}
                self.assertEqual(run["worker_config"], worker.get(
                    scenario, f"config/pb50/worker-burst{scenario[-1]}.json"))
        orders = [tuple(r["policy"] for r in runs if r["scenario"] == scenario) for scenario in COMMON]
        self.assertEqual(len(set(orders)), len(COMMON))

    def test_decay_config_adds_only_pb51_idle_decay(self):
        baseline = json.loads((pb50.ROOT / BASE).read_text())
        decay = json.loads((pb50.ROOT / DECAY).read_text())
        self.assertEqual(decay.pop("lrt_decay"), {"idle_ms": 10000})
        self.assertEqual(decay, baseline)


class PB52ScoreTests(unittest.TestCase):
    def test_clean_stage_passes_and_writes_both_reports(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()) as stdout:
            results = Path(directory)
            for run in pb52.plan("integrated"):
                write_run(results, run)
            result = pb52.score_stage("integrated", pb50.ROOT, results)
            self.assertEqual(result["overall"], "PASS")
            self.assertEqual({p["verdict"] for p in result["policies"].values()}, {"pass"})
            self.assertEqual(result["runs_without_events"], [])
            self.assertEqual(result["runs_without_events_count"], 0)
            self.assertEqual(result["pf6_ejections"], dict.fromkeys(POLICIES, 0))
            comparisons = result["config_hash_comparison"]["by_worker_config"]
            self.assertEqual(len(comparisons), 6)
            for group in comparisons.values():
                self.assertEqual(group["status"], "same recorded hash across applicable policies")
                self.assertNotIn("lrt-decay", group["config_hashes_by_policy"])
            for policy, data in result["policies"].items():
                path = DECAY if policy == "lrt-decay" else BASE
                self.assertEqual(data["proxy_config"], path)
                self.assertEqual(data["proxy_config_sha256"],
                                 hashlib.sha256((pb50.ROOT / path).read_bytes()).hexdigest())
                self.assertEqual(len(data["config_hashes"]), 2 if policy == "lrt" else 6)
            self.assertEqual(json.loads((results / "pb52-integrated-score.json").read_text()), result)
            md = (results / "pb52-integrated-score.md").read_text()
            self.assertIn("PF6 ejections", md)
            self.assertIn("PASS", md)
            self.assertIn("rr: pass", stdout.getvalue())

    def test_config_hash_drift_blocks_overall_pass(self):
        for policy, scenario in (("rr", "pf6"), ("lrt-decay", "pf2")):
            with self.subTest(policy=policy), tempfile.TemporaryDirectory() as directory:
                results = Path(directory)
                for run in pb52.plan("integrated"):
                    folder = write_run(results, run)
                    if (run["policy"], run["scenario"]) == (policy, scenario):
                        env_file = folder / "env.json"
                        env = json.loads(env_file.read_text())
                        env["config_hash"] = hashlib.sha256(b"changed config contents").hexdigest()
                        env_file.write_text(json.dumps(env))
                        proxy, worker = run["settings_config"], run["worker_config"]
                with contextlib.redirect_stdout(io.StringIO()) as stdout:
                    result = pb52.score_stage("integrated", pb50.ROOT, results)
                self.assertEqual(result["overall"], pb52.NOT_PASSED)
                self.assertEqual({p["verdict"] for p in result["policies"].values()}, {"pass"})
                self.assertEqual(stdout.getvalue().splitlines()[-1], pb52.NOT_PASSED)
                score_file = results / "pb52-integrated-score.json"
                reasons = json.loads(score_file.read_text())["config_hash_comparison"]["mismatches"]
                reason, = reasons
                for detail in ("different recorded hashes for the same config paths", proxy, worker):
                    self.assertIn(detail, reason)
                self.assertIn(reason, score_file.with_suffix(".md").read_text())
                self.assertIn(reason, stdout.getvalue())

    def test_mixed_valid_commits_block_overall_pass(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()) as stdout:
            results = Path(directory)
            for index, run in enumerate(pb52.plan("integrated")):
                write_run(results, run, commit="other-commit" if index == 0 else "pilot-commit")
            result = pb52.score_stage("integrated", pb50.ROOT, results)
            self.assertEqual(result["overall"], pb52.NOT_PASSED)
            self.assertEqual({p["verdict"] for p in result["policies"].values()}, {"pass"})
            self.assertEqual(stdout.getvalue().splitlines()[-1], pb52.NOT_PASSED)
            score_file = results / "pb52-integrated-score.json"
            reason = json.loads(score_file.read_text())["git_commit_mismatch"]
            self.assertIn("exactly one git_commit", reason)
            self.assertIn(reason, score_file.with_suffix(".md").read_text())
            self.assertIn(reason, stdout.getvalue())
            self.assertIn("multiple git_commit values", result["git_commit_warning"])

    def test_valid_attempt_requires_both_provenance_fields(self):
        for field in ("git_commit", "config_hash"):
            with self.subTest(field=field), tempfile.TemporaryDirectory() as directory:
                results = Path(directory)
                run = pb52.plan("integrated")[0]
                env_file = write_run(results, run) / "env.json"
                env = json.loads(env_file.read_text())
                del env[field]
                env_file.write_text(json.dumps(env))
                with self.assertRaisesRegex(ValueError, f"{run['id']}.*missing {field}"):
                    pb52.score_stage("integrated", pb50.ROOT, results)
                self.assertFalse(list(results.glob("*-score.*")))

    def test_each_rejection_is_attributed_to_its_own_policy_and_event(self):
        cases = {
            "X-1": ("rr", "pf6", [event("ejected", 10)]),
            "X-2": ("wrr", "pf3a", [event("ejected", 7)]),
            "X-3": ("lr", "pf1", [event("ejected", 10), event("ejected", 11, "worker2")]),
            "X-4": ("halb", "pf2", [event("ejected", 10), event("closed", 69)]),
        }
        cases["X-3 probes"] = ("p2c", "pf1", [event("probe_start", 10), event("probe_start", 11)])
        for name, (policy, scenario, events) in cases.items():
            with self.subTest(rule=name), tempfile.TemporaryDirectory() as directory:
                results = Path(directory)
                for run in pb52.plan("integrated"):
                    injected = (run["policy"], run["scenario"]) == (policy, scenario)
                    write_run(results, run, extra=events if injected else ())
                    if injected:
                        bad_run = run["id"]
                with contextlib.redirect_stdout(io.StringIO()):
                    result = pb52.score_stage("integrated", pb50.ROOT, results)
                self.assertTrue(result["overall"].startswith("NOT PASSED"))
                for other, data in result["policies"].items():
                    if other == policy:
                        self.assertEqual(data["verdict"], "fail")
                        rejection, = data["rejections"]
                        self.assertEqual((rejection["rule"], rejection["run_id"]), (name[:3], bad_run))
                        self.assertEqual(rejection["event"]["event"],
                                         "fault_cleared" if name == "X-4" else events[-1]["event"])
                        md = (results / "pb52-integrated-score.md").read_text()
                        self.assertIn(bad_run, md)
                        self.assertIn(name[:3], md)
                    else:
                        self.assertEqual(data["verdict"], "pass")
                        self.assertEqual(data["rejections"], [])
                if name == "X-1":
                    self.assertEqual(result["pf6_ejections"][policy], 1)

    def test_missing_events_underexposure_and_multiple_commits_are_reported(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()) as stdout:
            results = Path(directory)
            for run in pb52.plan("integrated"):
                missing = (run["policy"], run["scenario"]) == ("rr", "pf6")
                underexposed = (run["policy"], run["scenario"]) == ("lrt", "pf2")
                write_run(results, run, event_file=not missing, underexposed=underexposed,
                          commit="other-commit" if missing else "pilot-commit")
                if missing:
                    missing_id = run["id"]
            result = pb52.score_stage("integrated", pb50.ROOT, results)
            self.assertEqual(result["runs_without_events"], [missing_id])
            self.assertEqual(result["runs_without_events_count"], 1)
            self.assertEqual(result["policies"]["rr"]["verdict"], "not shown")
            self.assertEqual(result["policies"]["lrt"]["verdict"], "not shown")
            self.assertIsNone(result["pf6_ejections"]["rr"])
            self.assertEqual(result["git_commits"], ["other-commit", "pilot-commit"])
            self.assertIn("multiple git_commit values", stdout.getvalue())

    def test_exposure_repeat_supplies_coverage_and_retains_original_rejection(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()):
            results = Path(directory)
            for run in pb52.plan("integrated"):
                repeat = run["scenario"] == "pf2" and run["policy"] in ("rr", "lr")
                events = [event("probe_start", 10), event("probe_start", 11)] if repeat and run["policy"] == "rr" else ()
                write_run(results, run, underexposed=repeat, extra=events)
                if repeat:
                    repeat_id = run["id"].replace("-r0-x0", "-r0-x1")
                    write_run(results, dict(run, id=repeat_id))
            result = pb52.score_stage("integrated", pb50.ROOT, results)
            self.assertEqual(result["policies"]["rr"]["verdict"], "fail")
            self.assertEqual(result["policies"]["lr"]["verdict"], "pass")
            rr_pf2 = result["policies"]["rr"]["scenarios"]["pf2"]
            self.assertTrue(rr_pf2["exposed"])
            self.assertTrue(rr_pf2["run_id"].endswith("-r0-x1"))
            self.assertEqual([x["exposed"] for x in rr_pf2["attempts"]], [False, True])
            self.assertEqual(result["policies"]["rr"]["rejections"][0]["rule"], "X-3")

    def test_missing_stage_is_a_result_and_invalid_data_is_an_error(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()):
            results = Path(directory)
            result = pb52.score_stage("integrated", pb50.ROOT, results, prefix="empty")
            self.assertEqual({p["verdict"] for p in result["policies"].values()}, {"not shown"})
            self.assertIn("no git_commit", result["git_commit_warning"])

            run = pb52.plan("integrated")[0]
            folder = write_run(results, run)
            env_file = folder / "env.json"
            env = json.loads(env_file.read_text())
            env["load"]["faults"] = "wrong plan"
            env_file.write_text(json.dumps(env))
            with self.assertRaisesRegex(ValueError, f"{run['id']}.*faults"):
                pb52.score_stage("integrated", pb50.ROOT, results)
            self.assertFalse((results / "pb52-integrated-score.json").exists())

            (folder / "checks.json").write_text('{"run_valid":false}')
            retry = dict(run, id=run["id"].replace("-r0-x0", "-r1-x0"))
            write_run(results, retry, valid=False)
            result = pb52.score_stage("integrated", pb50.ROOT, results)
            data = result["policies"][run["policy"]]
            self.assertEqual(data["verdict"], "not shown")
            self.assertEqual(data["scenarios"][run["scenario"]]["run_id"], retry["id"])


class PB52RunnerTests(unittest.TestCase):
    def test_interrupted_attempt_is_retried_resumed_and_reported(self):
        for name, data in (("summary.json", ""), ("events.jsonl", '{"event":'), ("env.json", "{")):
            with self.subTest(file=name), tempfile.TemporaryDirectory() as directory:
                results = Path(directory)
                first, *remaining = pb52.plan("integrated")
                retry = pb52.attempt(first, "r1", "x0")
                for run in remaining:
                    write_run(results, run)

                def execute(command, _):
                    if command == first:
                        folder = write_run(results, command, valid=False, commit="pilot-commit-dirty")
                        env_file = folder / "env.json"
                        env = json.loads(env_file.read_text())
                        env["config_hash"] = "edited-config"
                        env_file.write_text(json.dumps(env))
                        (folder / name).write_text(data)
                    else:
                        write_run(results, command)

                with (patch.object(pb50, "execute", side_effect=execute) as calls,
                      patch.object(pb50, "host_ready", return_value=(True, "ready")),
                      contextlib.redirect_stdout(io.StringIO())):
                    pb52.run_stage("integrated", pb50.ROOT, results)
                    pb52.run_stage("integrated", pb50.ROOT, results)
                    folder = results / first["id"]
                    (folder / "checks.json").write_text('{"run_valid":true}')
                    with self.assertRaisesRegex(ValueError, first["id"]):
                        pb52.score_stage("integrated", pb50.ROOT, results)
                    self.assertFalse(list(results.glob("*-score.*")))
                    (folder / "checks.json").write_text('{"run_valid":false}')
                    result = pb52.score_stage("integrated", pb50.ROOT, results)

                self.assertEqual([call.args[0] for call in calls.call_args_list], [first, retry])
                self.assertEqual(result["overall"], "PASS")
                self.assertEqual(result["git_commits"], ["pilot-commit"])
                policy = result["policies"][first["policy"]]
                self.assertNotIn("edited-config", policy["config_hashes"])
                bad, good = policy["scenarios"][first["scenario"]]["attempts"]
                self.assertEqual((bad["run_id"], bad["valid"]), (first["id"], False))
                self.assertEqual((good["run_id"], good["valid"]), (retry["id"], True))
                if name != "env.json":
                    self.assertEqual(bad["git_commit"], "pilot-commit-dirty")
                    self.assertEqual(bad["config_hash"], "edited-config")

    def test_host_gate_retry_exposure_repeat_and_resume(self):
        first, following = pb52.plan("integrated")[:2]
        with tempfile.TemporaryDirectory() as directory:
            results = Path(directory)
            executed = []

            def execute(command, env):
                self.assertEqual(Path(env["root"]) / env["results"], results)
                self.assertEqual(shlex.split(os.environ["PILOT_COMMAND"]),
                                 ["env", "SCENARIO=pb52-pf1", "fake-pilot", "two words"])
                executed.append(command["id"])
                write_run(results, command, valid=command["id"] != first["id"],
                          underexposed=command["policy"] == first["policy"])

            stdout = io.StringIO()
            readiness = [(False, "waiting for AC Power")] + [(True, "ready")] * 4
            with (patch.object(pb52, "plan", return_value=[first, following]),
                  patch.object(pb50, "execute", side_effect=execute),
                  patch.object(pb50, "host_ready", side_effect=readiness),
                  patch.object(pb52.time, "sleep") as sleep,
                  patch.dict(os.environ, PILOT_COMMAND="fake-pilot 'two words'"),
                  contextlib.redirect_stdout(stdout)):
                pb52.run_stage("integrated", pb50.ROOT, results)
                pb52.run_stage("integrated", pb50.ROOT, results)
            sleep.assert_called_once()
            self.assertEqual(executed, [first["id"], first["id"].replace("-r0-x0", "-r1-x0"),
                                        first["id"].replace("-r0-x0", "-r0-x1"), following["id"]])
            self.assertIn("not exposed", stdout.getvalue())

    def test_second_invalid_attempt_stops_and_keeps_both_names(self):
        first, following = pb52.plan("integrated")[:2]
        with tempfile.TemporaryDirectory() as directory:
            results = Path(directory)
            (results / f"{first['id']}.driver.log").touch()

            def execute(command, _):
                write_run(results, command, valid=False)

            with (patch.object(pb52, "plan", return_value=[first, following]),
                  patch.object(pb50, "execute", side_effect=execute) as calls,
                  patch.object(pb50, "host_ready", return_value=(True, "ready")),
                  contextlib.redirect_stdout(io.StringIO())):
                with self.assertRaisesRegex(RuntimeError, "invalid runs.*owner"):
                    pb52.run_stage("integrated", pb50.ROOT, results)
                with self.assertRaisesRegex(RuntimeError, "invalid runs.*owner"):
                    pb52.run_stage("integrated", pb50.ROOT, results)
            self.assertEqual([call.args[0]["id"] for call in calls.call_args_list],
                             [first["id"].replace("-r0-x0", "-r1-x0")])


if __name__ == "__main__":
    unittest.main()
