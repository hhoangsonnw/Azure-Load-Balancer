"""Adversarial checks for PB-52 scoring, archive compatibility and restart."""
import contextlib
import hashlib
import io
import json
import shutil
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import pb50
import pb52
from test_pb52 import write_run


def score(results):
    stdout = io.StringIO()
    with contextlib.redirect_stdout(stdout):
        result = pb52.score_stage("integrated", pb50.ROOT, results)
    return result, stdout.getvalue().splitlines()[-1]


def change_env(folder, *, env_fields=None, load_fields=None):
    path = folder / "env.json"
    env = json.loads(path.read_text())
    env.update(env_fields or {})
    env["load"].update(load_fields or {})
    path.write_text(json.dumps(env))


class PB52AdversarialTests(unittest.TestCase):
    def test_one_bad_required_run_prevents_an_otherwise_complete_pass(self):
        for status in ("missing", "invalid", "not exposed", "missing evidence", "env mismatch"):
            with self.subTest(status=status), tempfile.TemporaryDirectory() as directory:
                results = Path(directory)
                for run in pb52.plan("integrated"):
                    if (run["policy"], run["scenario"]) != ("rr", "pf2"):
                        write_run(results, run)
                    elif status != "missing":
                        folder = write_run(results, run, valid=status != "invalid",
                                           underexposed=status == "not exposed",
                                           event_file=status != "missing evidence")
                        if status == "env mismatch":
                            change_env(folder, load_fields={"policy": "wrr"})
                if status == "env mismatch":
                    with self.assertRaisesRegex(ValueError, r"rr-.*env\.json load mismatch: policy"):
                        score(results)
                    self.assertFalse(list(results.glob("*-score.*")))
                    continue

                result, line = score(results)
                self.assertEqual(result["policies"]["rr"]["scenarios"]["pf2"]["status"], status)
                self.assertEqual({p for p, row in result["policies"].items() if row["verdict"] != "pass"}, {"rr"})
                self.assertNotEqual(result["overall"], "PASS")
                self.assertNotEqual(line, "PASS")
                print(f"{status}: rr={result['policies']['rr']['verdict']}, {line}")

    def test_wrong_target_or_weak_worker_cannot_pass_the_plan(self):
        # The integrated runner sends all traffic through the proxy with no weak worker.
        for key, value in (("target", "http://worker1:8080"), ("weak", "a")):
            with self.subTest(key=key), tempfile.TemporaryDirectory() as directory:
                results = Path(directory)
                for run in pb52.plan("integrated"):
                    folder = write_run(results, run)
                    change_env(folder, load_fields={"target": "http://proxy:8080", "weak": "none"})
                    if (run["policy"], run["scenario"]) == ("rr", "pf2"):
                        change_env(folder, load_fields={key: value})
                try:
                    result, line = score(results)
                except ValueError as exc:
                    self.assertIn(key, str(exc))
                    self.assertFalse(list(results.glob("*-score.*")))
                    continue
                verdict = result["policies"]["rr"]["verdict"]
                self.assertTrue(verdict != "pass" and line != "PASS",
                                f"rr PF2 recorded {key}={value}; rr={verdict}, scorer printed {line}")

    def test_config_hash_drift_cannot_pass_ac49(self):
        with tempfile.TemporaryDirectory() as directory:
            results = Path(directory)
            for run in pb52.plan("integrated"):
                folder = write_run(results, run)
                if (run["policy"], run["scenario"]) == ("rr", "pf6"):
                    change_env(folder, env_fields={
                        "config_hash": hashlib.sha256(b"changed config contents").hexdigest(),
                    })
            result, line = score(results)
            group = result["config_hash_comparison"]["by_worker_config"]["config/worker.json"]
            self.assertEqual(group["status"], "different recorded hashes for the same config paths")
            self.assertNotEqual(group["config_hashes_by_policy"]["rr"], group["config_hashes_by_policy"]["wrr"])
            self.assertNotEqual(line, "PASS", f"AC-49: same config paths, distinct hashes: {group['status']}")

    def test_mixed_git_commits_are_visible_in_an_otherwise_complete_score(self):
        with tempfile.TemporaryDirectory() as directory:
            results = Path(directory)
            for run in pb52.plan("integrated"):
                commit = "other-commit" if (run["policy"], run["scenario"]) == ("rr", "pf6") else "pilot-commit"
                write_run(results, run, commit=commit)
            result, line = score(results)
            self.assertEqual(result["git_commits"], ["other-commit", "pilot-commit"])
            self.assertIn("multiple git_commit values", result["git_commit_warning"])
            self.assertEqual(result["overall"], line)
            print(f"mixed commits: {result['git_commit_warning']}; final line = {line}")

    def test_interrupted_driver_log_is_preserved_through_exposure_retry(self):
        planned = pb52.plan("integrated")[0]
        initial, retry, repeat = (pb52.attempt(planned, r, x) for r, x in
                                  (("r0", "x0"), ("r1", "x0"), ("r0", "x1")))
        with tempfile.TemporaryDirectory() as directory:
            results = Path(directory)
            executed = []

            def execute(command, _):
                folder = results / command["id"]
                with pb52.driver_log(folder).open("x") as driver:
                    driver.write(command["id"])
                executed.append(command["id"])
                if command == initial:
                    raise InterruptedError("driver stopped before creating the run folder")
                write_run(results, command, underexposed=True)

            with (patch.object(pb52, "plan", return_value=[planned]),
                  patch.object(pb50, "execute", side_effect=execute),
                  patch.object(pb50, "host_ready", return_value=(True, "ready")),
                  contextlib.redirect_stdout(io.StringIO())):
                with self.assertRaisesRegex(InterruptedError, "before creating the run folder"):
                    pb52.run_stage("integrated", pb50.ROOT, results)
                self.assertFalse((results / initial["id"]).exists())
                pb52.run_stage("integrated", pb50.ROOT, results)
                pb52.run_stage("integrated", pb50.ROOT, results)
            self.assertEqual(executed, [initial["id"], retry["id"], repeat["id"]])
            self.assertEqual(pb52.driver_log(results / initial["id"]).read_text(), initial["id"])
            print(f"interrupted driver retained; executed once each: {', '.join(executed)}")

    def test_reader_accepts_unchanged_real_pb50_pf2_archive(self):
        seed = 101
        historical = pb50.make_run("screening", "pf2", "rr", "f5-c2000", seed, *pb50.fault_parameters(seed))
        source = pb50.ROOT / "results" / "pilot" / historical["id"]
        with tempfile.TemporaryDirectory() as directory:
            archive = Path(directory) / source.name
            archive.mkdir()
            for name in ("env.json", "checks.json", "summary.json", "events.jsonl"):
                shutil.copyfile(source / name, archive / name)
            evidence, record = pb52.read_attempt(historical, archive)
            self.assertTrue(evidence["valid"] and evidence["event_file"] and evidence["exposed"])
            self.assertEqual((evidence["attempts"], evidence["successes"], evidence["ejections"]),
                             (143499, 143479, 1))
            self.assertTrue(evidence["git_commit"])
            self.assertTrue(evidence["config_hash"])
            (start, clear, _), = pb50.fault_instances(record["events"], "worker1")
            self.assertLess(pb50.parse_time(start["time"]), pb50.parse_time(clear["time"]))
            self.assertEqual((clear["received"], clear["failed"]), (20, 20))

            planned = next(run for run in pb52.plan("integrated") if
                           (run["policy"], run["scenario"]) == ("rr", "pf2"))
            with self.assertRaisesRegex(ValueError, r"env\.json load mismatch: seed=101"):
                pb52.read_attempt(planned, archive)
            print(f"real archive {source.name}: {evidence['attempts']} attempts, {evidence['successes']} "
                  f"successes, {evidence['ejections']} ejection, exposed")


if __name__ == "__main__":
    unittest.main()
