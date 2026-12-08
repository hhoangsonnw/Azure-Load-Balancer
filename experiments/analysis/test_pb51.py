import contextlib
import io
import json
import os
import random
import shlex
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import pb50
import pb51


GIT_COMMIT = "0123456789abcdef0123456789abcdef01234567"
INCLUSION = ("CRITERIA 2 AND 3 HOLD: include only if go test ./internal/router/... "
             "-run 'TestLRTLimitation|TestLRTVariant' passes at commit 0123456")


class PB51PlanTests(unittest.TestCase):
    def test_plan_counts_seeds_and_budget(self):
        pilot = pb51.plan("pilot")
        evaluation = pb51.plan("evaluation")
        self.assertEqual(len(pilot), 20)
        self.assertEqual(len(evaluation), 20)
        self.assertLessEqual(len(pilot) + len(evaluation), 60)
        self.assertLessEqual(2 * len(evaluation), 60)  # At most one retry per run.
        self.assertTrue({run["id"] for run in pilot}.isdisjoint(run["id"] for run in evaluation))
        for stage, runs, first_seed in (("pilot", pilot, 301), ("evaluation", evaluation, 401)):
            self.assertEqual({run["seed"] for run in runs}, set(range(first_seed, first_seed + 5)))
            for seed in range(first_seed, first_seed + 5):
                for scenario in ("pf4", "pf6"):
                    with self.subTest(stage=stage, seed=seed, scenario=scenario):
                        pair = [run for run in runs if (run["seed"], run["scenario"]) == (seed, scenario)]
                        expected = ["lrt-decay", "lrt"]
                        random.Random(f"{seed}:{scenario}").shuffle(expected)
                        self.assertEqual([run["policy"] for run in pair], expected)
                        for run in pair:
                            self.assertEqual((run["o"], run["u"]), pb50.fault_parameters(seed))
                            setting = "decay" if run["policy"] == "lrt-decay" else "off"
                            self.assertEqual(run["id"], f"pb51-{stage}-{scenario}-{run['policy']}-{setting}-s{seed}-r0-x0")
                            self.assertEqual(run["min_success"], 10000)
                        self.assertEqual(len({run["faults"] for run in pair}), 1)

    def test_fault_strings(self):
        self.assertEqual(pb51.faults_for("pf4", .123, 4.5), "worker1:5.123:29.5")
        self.assertEqual(pb51.faults_for("pf4", 0, 10), "worker1:5:35")
        self.assertEqual(pb51.faults_for("pf6", 1, 2), "")

    def test_configs_only_change_idle_decay_and_worker_fault(self):
        def config(path):
            return json.loads((pb50.ROOT / path).read_text())

        proxy_path = "config/pb51/proxy-decay.json"
        proxy_base = "config/proxy.compose.json"
        proxy = config(proxy_path)
        self.assertEqual(proxy.pop("lrt_decay"), {"idle_ms": 10000})
        self.assertEqual(proxy, config(proxy_base))
        self.assertNotIn("passive_health", proxy)

        worker_path = "config/pb51/worker-slowdown200.json"
        worker = config(worker_path)
        worker_base = config("config/worker.fault-sample.json")
        self.assertEqual(worker.pop("workload_fault"), {"profile": "slowdown", "delay_ms": 200})
        del worker_base["workload_fault"]
        self.assertEqual(worker, worker_base)

        for run in pb51.plan("pilot") + pb51.plan("evaluation"):
            self.assertEqual(run["settings_config"], proxy_path if run["policy"] == "lrt-decay" else proxy_base)
            self.assertEqual(run["worker_config"], worker_path if run["scenario"] == "pf4" else "config/worker.json")

    def test_pf4_slowdown_fits_forwarding_timeouts(self):
        directory = pb50.ROOT / "config/pb51"
        worker = json.loads((directory / "worker-slowdown200.json").read_text())
        transport = json.loads((directory / "proxy-decay.json").read_text())["transport"]
        delay = worker["workload_fault"]["delay_ms"]
        header = transport["response_header_timeout_ms"]
        deadline = transport["forward_deadline_ms"]
        self.assertTrue(delay < header < deadline,
                        f"expected delay_ms ({delay}) < response_header_timeout_ms ({header}) "
                        f"< forward_deadline_ms ({deadline})")


class PB51RunnerTests(unittest.TestCase):
    def test_shared_runner_waits_resumes_and_retries_once(self):
        runs = pb51.plan("pilot", "smoke")
        for retry_valid in (True, False):
            with self.subTest(retry_valid=retry_valid), tempfile.TemporaryDirectory() as directory:
                completed, first, following = runs[:3]
                root = Path(directory)
                recorded = root / completed["id"]
                recorded.mkdir()
                (recorded / "checks.json").write_text('{"run_valid":true}')
                (recorded / "env.json").write_text('{"config_hash":"shared-attempt-hash"}')
                executed = []

                def fake_execute(command, env):
                    executed.append(command["id"])
                    scenario = command["scenario"]
                    self.assertEqual(os.environ["ASSIGNMENT_LOG"], str(scenario == "pf4").lower())
                    self.assertEqual(shlex.split(os.environ["PILOT_COMMAND"]),
                                     ["env", f"SCENARIO=pb51-{scenario}", "fake-pilot", "two words"])
                    folder = Path(env["root"]) / env["results"] / command["id"]
                    folder.mkdir()
                    valid = command["id"] == following["id"] or (retry_valid and "-r1-" in command["id"])
                    (folder / "checks.json").write_text(json.dumps({"run_valid": valid}))
                    (folder / "env.json").write_text('{"config_hash":"shared-attempt-hash"}')

                readiness = [(False, "waiting for AC Power")] + [(True, "ready")] * 3
                with (patch.object(pb51, "plan", return_value=[completed, first, following]),
                      patch.object(pb50, "host_ready", side_effect=readiness),
                      patch.object(pb50.time, "sleep") as sleep,
                      patch.object(pb51, "execute", side_effect=fake_execute),
                      patch.dict(os.environ, PILOT_COMMAND="fake-pilot 'two words'"),
                      contextlib.redirect_stdout(io.StringIO())):
                    if retry_valid:
                        pb51.run_stage("pilot", root, ".", "smoke")
                        pb51.run_stage("pilot", root, ".", "smoke")
                    else:
                        with self.assertRaisesRegex(RuntimeError, "invalid runs"):
                            pb51.run_stage("pilot", root, ".", "smoke")
                    sleep.assert_called_once_with(5)

                expected = [first["id"], first["id"].replace("-r0-x0", "-r1-x0")]
                if retry_valid:
                    expected.append(following["id"])
                self.assertEqual(executed, expected)


class PB51ScoreTests(unittest.TestCase):
    def write_runs(self, results, stage, *, bad_share=None, p95=(2, 2.1), retry=False, shared_hash=False):
        for run in pb51.plan(stage):
            run_id = run["id"]
            decay = run["policy"] == "lrt-decay"
            if retry and run["scenario"] == "pf4" and decay:
                invalid = results / run_id
                invalid.mkdir()
                (invalid / "checks.json").write_text('{"run_valid":false}')
                run_id = run_id.replace("-r0-x0", "-r1-x0")
            folder = results / run_id
            folder.mkdir()

            def write_json(name, data):
                (folder / name).write_text(json.dumps(data))

            load = {"policy": run["policy"], "seed": run["seed"], "faults": run["faults"],
                    "proxy_config": run["settings_config"], "worker_config": run["worker_config"],
                    "rate_per_s": 2050, "warmup": "30s", "duration": "70s", "vus": 50,
                    "min_success": 10000, "mix": "light"}
            config_hash = f"{run['policy']}-{run['scenario']}-hash"
            if shared_hash:
                config_hash = f"shared-{run['scenario']}-hash"
            write_json("env.json", {"load": load, "git_commit": GIT_COMMIT, "config_hash": config_hash})
            write_json("checks.json", {"run_valid": True, "dropped_share": 0.003})
            p95_pair = p95[run["seed"]] if isinstance(p95, dict) else p95
            measured = {"p(95)": p95_pair[decay]}
            if decay:
                measured.update({"p(99)": 3.4, "avg": 1.8})
            write_json("summary.json", {"metrics": {"http_req_duration": {"p(95)": 999},
                                                     "measured_success_duration": measured}})
            events = folder / "events.jsonl"
            if run["scenario"] == "pf6":
                events.touch()
                continue

            start = "2026-01-01T00:00:25.000000001Z"
            end = "2026-01-01T00:00:55.000000001Z"
            injection = "2026-01-01T00:00:05.000000001Z"
            events.write_text(json.dumps({"event": "fault_injected", "backend": "worker1", "time": injection}) + "\n"
                              + json.dumps({"event": "fault_cleared", "backend": "worker1",
                                            "time": start, "received": 1729}) + "\n")
            if bad_share == (run["seed"], "missing") and decay:
                continue
            recovered = int(decay)
            if bad_share == (run["seed"], run["policy"]):
                recovered = 0 if decay else 2
            rows = [(start, "worker1" if recovered >= 1 else "worker2"),
                    (end, "worker1" if recovered == 2 else "worker2")]
            rows.extend([("2026-01-01T00:00:40Z", "worker3")] * 8)
            # Both excluded assignments would change the pass/fail result if counted.
            rows.extend([("2026-01-01T00:00:25Z", "worker1"),
                         ("2026-01-01T00:00:55.000000002Z", "worker1")])
            rows.extend([(injection, "worker2"), ("2026-01-01T00:00:05Z", "worker1")])
            log = []
            for timestamp, backend in rows:
                entry = {"msg": "assignment", "assigned_at": timestamp, "backend": backend,
                         "time": "2026-01-01T00:00:56Z", "class": "light", "policy": run["policy"]}
                log.append(f"proxy-1 | {entry['time']} {json.dumps(entry)}\n")
            (folder / "services.log").write_text("".join(log))

    def score(self, stage="evaluation", **fixture):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()) as output:
            results = Path(directory) / "results"
            results.mkdir()
            self.write_runs(results, stage, **fixture)
            pb51.score_stage(stage, directory, "results")
            return output.getvalue()

    def test_pf4_and_pf6_pass_with_valid_retry(self):
        output = self.score(retry=True)
        self.assertIn("-s401-r1-x0 worker1 share=10%", output)
        self.assertIn("-s401-r0-x0 worker1 share=0%", output)
        self.assertEqual(output.count(" PASS"), 5)
        self.assertIn("PF6 seed 401 lrt-decay=2.1 ms lrt=2 ms delta=0.1 ms T=0.10 ms", output)
        self.assertIn("lrt-decay git_commit=" + GIT_COMMIT, output)
        self.assertIn("lrt-decay PF4 config_hash=lrt-decay-pf4-hash", output)
        self.assertIn("lrt-decay PF6 config_hash=lrt-decay-pf6-hash", output)
        self.assertIn("-s401-r1-x0 recovery worker1 assignments=1/10 fault worker1 assignments=1/2 "
                      "dropped share=0.3%", output)
        self.assertIn("PF6 seed 401 P99 lrt-decay=3.4 ms lrt=unavailable", output)
        self.assertIn("PF6 seed 401 mean lrt-decay=1.8 ms lrt=unavailable", output)
        self.assertIn(INCLUSION, output)
        self.assertIn("PF6 every seed within T: yes (seeds 401, 402, 403, 404, 405)", output)

    def test_score_keeps_both_policies_when_config_hash_matches(self):
        output = self.score(retry=True, shared_hash=True)
        for policy in ("lrt", "lrt-decay"):
            self.assertIn(f"{policy} PF4 config_hash=shared-pf4-hash", output)
            self.assertIn(f"{policy} PF6 config_hash=shared-pf6-hash", output)
        self.assertIn("PF6 seed 401 lrt-decay=2.1 ms lrt=2 ms", output)
        self.assertIn(INCLUSION, output)

    def test_pf4_rejects_either_policy_on_one_seed(self):
        for policy in ("lrt-decay", "lrt", "missing"):
            with self.subTest(policy=policy):
                output = self.score(bad_share=(403, policy))
                self.assertIn("PF4 seed 403 FAIL", output)
                self.assertEqual(output.count(" PASS"), 4)
                self.assertIn("DO NOT INCLUDE\ncriterion 2 failed for PF4 seeds 403", output)
                if policy == "missing":
                    self.assertIn("services.log", output)

    def test_pf6_uses_each_seed_tolerance_then_takes_median(self):
        pairs = dict(zip(range(401, 406), [(1, 1.1), (2, 2.1), (10, 10.49), (10, 10.6), (1, 1.2)]))
        output = self.score(p95=pairs)
        self.assertIn("median delta=0.2 ms median(delta - T)=0.00 ms", output)
        self.assertIn(INCLUSION + "\nPF6 every seed within T: no (seeds 404, 405)", output)

        pairs[401] = (1, 1.11)
        output = self.score(p95=pairs)
        self.assertIn("median delta=0.2 ms median(delta - T)=0.01 ms", output)
        self.assertIn("DO NOT INCLUDE\ncriterion 3 failed", output)

    def test_pilot_reports_numbers_without_an_inclusion_decision(self):
        output = self.score("pilot", p95=(1, 1.2))
        self.assertTrue(output.startswith("PILOT\n"))
        self.assertIn("PF4 seed 301 PASS", output)
        self.assertIn("PF6 median delta=0.2 ms median(delta - T)=0.1 ms", output)
        self.assertNotIn("INCLUDE", output)


if __name__ == "__main__":
    unittest.main()
