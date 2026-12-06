import contextlib
import io
import json
import shutil
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import pb51
import test_pb51
from test_pb51 import INCLUSION


class PB51AdversarialScoreTests(unittest.TestCase):
    write_runs = test_pb51.PB51ScoreTests.write_runs

    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.results = self.root / "results"
        self.results.mkdir()

    def score(self, stage="evaluation"):
        with (patch.object(pb51.pb50, "ROOT", self.root),
              patch("sys.argv", ["pb51.py", "score", stage, "--results", "results"]),
              contextlib.redirect_stdout(io.StringIO()) as output):
            pb51.main()
        return output.getvalue()

    def folder(self, scenario, policy, seed=403):
        return next(self.results / run["id"] for run in pb51.plan("evaluation")
                    if (run["scenario"], run["policy"], run["seed"]) == (scenario, policy, seed))

    def assert_decision(self, output, expected):
        decisions = [line for line in output.splitlines()
                     if line.startswith(("CRITERIA 2 AND 3 HOLD", "DO NOT INCLUDE"))]
        self.assertEqual(decisions, [expected], output)

    def set_p95(self, folder, p95):
        summary = folder / "summary.json"
        data = json.loads(summary.read_text())
        data["metrics"]["measured_success_duration"]["p(95)"] = p95
        summary.write_text(json.dumps(data))

    def test_adversarial_pf4_share_and_window_boundaries(self):
        self.write_runs(self.results, "evaluation")
        start = "2026-01-01T00:00:25.100Z"
        end = "2026-01-01T00:00:55.100Z"

        def write_log(policy, first_backend):
            folder = self.folder("pf4", policy)
            clear = {"event": "fault_cleared", "backend": "worker1", "time": start}
            (folder / "events.jsonl").write_text(json.dumps(clear) + "\n")
            rows = [
                (start, first_backend),
                (end, "worker2"),
                ("2026-01-01T00:00:25.099Z", "worker1"),
                ("2026-01-01T00:00:55.101Z", "worker1"),
            ] + [("2026-01-01T00:00:40Z", "worker3")] * 8
            with (folder / "services.log").open("w") as log:
                for assigned_at, backend in rows:
                    entry = {"msg": "assignment", "assigned_at": assigned_at,
                             "backend": backend, "policy": policy, "class": "light"}
                    print(f"proxy-1 | 2026-01-01T00:00:56Z {json.dumps(entry)}", file=log)

        write_log("lrt-decay", "worker1")
        write_log("lrt", "worker2")
        output = self.score()
        self.assertIn(f"{self.folder('pf4', 'lrt-decay').name} worker1 share=10%\n", output)
        self.assertIn(f"{self.folder('pf4', 'lrt').name} worker1 share=0%\n", output)
        self.assertEqual(output.count(" PASS"), 5)
        self.assert_decision(output, INCLUSION)

        write_log("lrt", "worker1")
        output = self.score()
        self.assertIn(f"{self.folder('pf4', 'lrt').name} worker1 share=10%\n", output)
        self.assertIn("PF4 seed 403 FAIL (requires lrt-decay >= 10% and lrt < 10%)", output)
        self.assertEqual(output.count(" PASS"), 4)
        self.assert_decision(output, "DO NOT INCLUDE")

    def test_adversarial_pf4_unscorable_artifacts(self):
        self.write_runs(self.results, "evaluation")
        folder = self.folder("pf4", "lrt-decay")
        events = folder / "events.jsonl"
        log = folder / "services.log"
        clear = events.read_text()
        assignments = log.read_text()
        cases = [
            ("missing worker1 clear", clear.replace("worker1", "worker2"), assignments,
             "expected one worker1 fault_cleared event"),
            ("duplicate worker1 clear", clear * 2, assignments,
             "expected one worker1 fault_cleared event"),
            ("empty recovery window", clear, assignments.replace("2026-01-01T00:", "2026-01-01T01:"),
             "no proxy assignments in the PF4 recovery window"),
            ("truncated assignment", clear, assignments + 'proxy-1 | 2026-01-01T00:00:40Z {"msg":',
             "Expecting value"),
        ]
        for name, event_data, log_data, reason in cases:
            with self.subTest(name=name):
                events.write_text(event_data)
                log.write_text(log_data)
                output = self.score()
                self.assertIn(f"{folder.name} unavailable ({reason}", output)
                self.assertIn("PF4 seed 403 FAIL (share unavailable)", output)
                self.assertEqual(output.count(" PASS"), 4)
                self.assert_decision(output, "DO NOT INCLUDE")

    def test_adversarial_pf4_non_json_log_lines(self):
        self.write_runs(self.results, "evaluation")
        folder = self.folder("pf4", "lrt-decay")
        log = folder / "services.log"
        log.write_text("startup diagnostics without a service prefix\n"
                       "proxy-1 | 2026-01-01T00:00:40Z text diagnostics\n" + log.read_text())
        output = self.score()
        self.assertIn(f"{folder.name} worker1 share=10%\n", output)
        self.assert_decision(output, INCLUSION)

    def test_adversarial_pf4_missing_diagnostics_do_not_change_score(self):
        self.write_runs(self.results, "evaluation")
        folder = self.folder("pf4", "lrt-decay")
        events = folder / "events.jsonl"
        events.write_text(events.read_text().splitlines()[1] + "\n")
        (folder / "checks.json").write_text('{"run_valid":true,"dropped_share":"unavailable"}')
        output = self.score()
        self.assertIn(f"{folder.name} recovery worker1 assignments=1/10 fault worker1 assignments=unavailable "
                      "dropped share unavailable", output)
        self.assert_decision(output, INCLUSION)

    def test_adversarial_stage_identity_conflicts(self):
        for stage in ("evaluation", "pilot"):
            with self.subTest(stage=stage):
                self.write_runs(self.results, stage)
                run = next(run for run in pb51.plan(stage)
                           if (run["policy"], run["scenario"]) == ("lrt", "pf6"))
                env = self.results / run["id"] / "env.json"
                data = json.loads(env.read_text())
                env.write_text(json.dumps({**data, "git_commit": "f" * 40, "config_hash": "other-hash"}))
                output = self.score(stage)
                self.assertIn(f"lrt git_commit={test_pb51.GIT_COMMIT}, " + "f" * 40, output)
                self.assertIn("lrt PF6 config_hash=lrt-pf6-hash, other-hash", output)
                if stage == "evaluation":
                    self.assert_decision(output, "DO NOT INCLUDE")
                    prefix = "\n"
                else:
                    self.assertNotIn("INCLUDE", output)
                    self.assertNotIn("CRITERIA 2 AND 3 HOLD", output)
                    prefix = "\nWARNING: "
                self.assertIn(prefix + "git_commit differs across the stage", output)
                self.assertIn(prefix + "config_hash differs for lrt PF6", output)

    def test_adversarial_missing_identity_fails_closed(self):
        self.write_runs(self.results, "evaluation")
        env = self.folder("pf4", "lrt-decay") / "env.json"
        data = json.loads(env.read_text())
        del data["git_commit"]
        del data["config_hash"]
        env.write_text(json.dumps(data))
        output = self.score()
        self.assertIn(f"{env.parent.name} missing git_commit", output)
        self.assertIn(f"{env.parent.name} missing config_hash", output)
        self.assert_decision(output, "DO NOT INCLUDE")

    def test_adversarial_missing_seed_or_pair(self):
        self.write_runs(self.results, "evaluation")
        seed_folders = [self.results / run["id"] for run in pb51.plan("evaluation")
                        if run["seed"] == 403]
        for name, missing, reasons in (
            ("whole seed", seed_folders,
             ("PF4 seed 403 FAIL (share unavailable)", "PF6 seed 403 P95 pair unavailable")),
            ("one PF4 run", [self.folder("pf4", "lrt")], ("PF4 seed 403 FAIL (share unavailable)",)),
            ("one PF6 run", [self.folder("pf6", "lrt")],
             ("PF6 seed 403 P95 pair unavailable", "criterion 3 lacks all five PF6 P95 pairs")),
        ):
            with self.subTest(name=name):
                for folder in missing:
                    folder.rename(self.root / folder.name)
                try:
                    output = self.score()
                    for reason in reasons:
                        self.assertIn(reason, output)
                    if name == "one PF6 run":
                        self.assertEqual(output.count(" PASS"), 5)
                    self.assert_decision(output, "DO NOT INCLUDE")
                finally:
                    for folder in missing:
                        (self.root / folder.name).rename(folder)

    def test_adversarial_retry_replaces_invalid_r0(self):
        self.write_runs(self.results, "evaluation")
        r0 = self.folder("pf4", "lrt-decay")
        r1 = r0.with_name(r0.name.replace("-r0-x0", "-r1-x0"))
        shutil.copytree(r0, r1)
        (r0 / "checks.json").write_text('{"run_valid":false}')
        output = self.score()
        self.assertIn(f"{r1.name} worker1 share=10%\n", output)
        self.assert_decision(output, INCLUSION)

    def test_adversarial_valid_unscorable_r0_fails_closed(self):
        self.write_runs(self.results, "evaluation")
        r0 = self.folder("pf4", "lrt-decay")
        r1 = r0.with_name(r0.name.replace("-r0-x0", "-r1-x0"))
        shutil.copytree(r0, r1)
        # An unscorable valid run is never silently replaced. The owner reruns it under
        # a new run name because each run name is used once.
        (r0 / "events.jsonl").write_text("")
        output = self.score()
        run_lines = [line for line in output.splitlines()
                     if line.startswith((f"{r0.name} ", f"{r1.name} "))]
        self.assertEqual(run_lines, [f"{r0.name} unavailable (expected one worker1 fault_cleared event)"])
        self.assert_decision(output, "DO NOT INCLUDE")

    def test_adversarial_pf6_median_boundary_and_tolerance(self):
        pairs = dict(zip(range(401, 406), [(1, 1.09), (10, 10.49), (4, 4.2), (20, 21.001), (0, 0.101)]))
        self.write_runs(self.results, "evaluation", p95=pairs)
        output = self.score()
        self.assertIn("PF6 seed 401 lrt-decay=1.09 ms lrt=1 ms delta=0.09 ms T=0.1 ms", output)
        self.assertIn("PF6 seed 402 lrt-decay=10.49 ms lrt=10 ms delta=0.49 ms T=0.50 ms", output)
        self.assertIn("median(delta - T)=0.00 ms", output)
        self.assert_decision(output, INCLUSION)

        self.set_p95(self.folder("pf6", "lrt-decay"), 4.200001)
        output = self.score()
        self.assertIn("median(delta - T)=0.000001 ms", output)
        self.assertIn("criterion 3 failed because PF6 median(delta - T) exceeds zero", output)
        self.assert_decision(output, "DO NOT INCLUDE")

    def test_adversarial_pf6_rejects_invalid_p95(self):
        self.write_runs(self.results, "evaluation")
        folder = self.folder("pf6", "lrt-decay")
        for value in (float("nan"), -0.000001):
            with self.subTest(p95=value):
                self.set_p95(folder, value)
                output = self.score()
                self.assertIn(f"{folder.name} unavailable (measured P95 must be finite and nonnegative)", output)
                self.assertIn("PF6 seed 403 P95 pair unavailable", output)
                self.assertEqual(output.count(" PASS"), 5)
                self.assert_decision(output, "DO NOT INCLUDE")

    def test_adversarial_pilot_never_decides(self):
        self.write_runs(self.results, "pilot")
        output = self.score("pilot")
        self.assertEqual(output.count(" PASS"), 5)
        self.assertNotIn("INCLUDE", output)

        decay = next(run for run in pb51.plan("pilot") if run["policy"] == "lrt-decay"
                     and run["scenario"] == "pf4")
        (self.results / decay["id"] / "checks.json").write_text('{"run_valid":false}')
        output = self.score("pilot")
        self.assertIn(f"PF4 seed {decay['seed']} FAIL", output)
        self.assertNotIn("INCLUDE", output)


class PB51AdversarialPlanTests(unittest.TestCase):
    def test_adversarial_plan_invariants(self):
        pilot = pb51.plan("pilot", "shared-51")
        evaluation = pb51.plan("evaluation", "shared-51")
        self.assertEqual(len(pilot), 20)
        self.assertEqual(len(evaluation), 20)
        runs = pilot + evaluation
        self.assertEqual(len(runs), 40)
        self.assertLessEqual(len(runs), 60)
        pilot_seeds = {run["seed"] for run in pilot}
        evaluation_seeds = {run["seed"] for run in evaluation}
        self.assertEqual(len(pilot_seeds), 5)
        self.assertEqual(len(evaluation_seeds), 5)
        self.assertTrue(pilot_seeds.isdisjoint(evaluation_seeds))
        self.assertTrue((pilot_seeds | evaluation_seeds).isdisjoint({101, 201, 202, 203, 204, 205}))

        ids = [run["id"] for run in runs]
        self.assertEqual(len(set(ids)), len(ids))
        self.assertTrue({run["id"] for run in pilot}.isdisjoint(run["id"] for run in evaluation))
        for run_id in ids:
            with self.subTest(run_id=run_id):
                self.assertTrue(run_id.startswith("shared-51-"))
                self.assertRegex(run_id, r"\A[a-z0-9][a-z0-9-]*\Z")
