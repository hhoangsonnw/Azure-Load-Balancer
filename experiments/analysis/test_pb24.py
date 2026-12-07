import contextlib
import csv
from decimal import Decimal
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import pb24


HEADER = ("run_id utc_start location scenario seed policy ingress cpu_limits offered_rps attempts successes "
          "dropped p50_ms p95_ms p99_ms cpu_sd fallback_rate credits_min detection_s repair_s cost_usd "
          "run_valid invalid_reason git_commit config_hash").split()
LOAD_KEYS = {
    "RATE": "rate_per_s", "DURATION": "duration", "MIX": "mix", "TARGET": "target",
    "WEAK": "weak", "VUS": "vus", "PROXY_CONFIG": "proxy_config", "WORKER_CONFIG": "worker_config",
    "SEED": "seed", "POLICY": "policy", "WARMUP": "warmup", "MIN_SUCCESS": "min_success", "FAULTS": "faults",
}


class FakeLab(pb24.Records):
    def __init__(self, root, outcome):
        super().__init__(root)
        self.results.mkdir(parents=True)
        self.outcome = outcome
        self.calls = []

    def write(self, name, env, *, valid=True, attempts=10500, successes=10500, dropped=0,
              peak=160, p95=2, class_latency=None, commit="abc", invalid_reason="invalid test run"):
        folder = self.results / name
        folder.mkdir()
        (folder / "env.json").write_text(json.dumps({
            "git_commit": commit, "name": name, "scenario": env["SCENARIO"],
            "load": {key: env[setting] for setting, key in LOAD_KEYS.items()},
        }))
        checks = {
            "run_valid": valid, "class_latency": class_latency or {},
            "generator_cpu_peak_pct": peak, "generator_cpu_limit_pct": 160,
            "worker_cpu_cores": {"worker1": 0.5, "worker2": 0.2, "worker3": 0.2},
        }
        (folder / "checks.json").write_text(json.dumps(checks))
        row = dict.fromkeys(HEADER, "not_applicable")
        row.update(run_id=name, git_commit=commit, run_valid=str(valid).lower(), offered_rps=env["RATE"],
                   scenario=env["SCENARIO"], attempts=attempts, successes=successes, dropped=dropped, p95_ms=p95,
                   invalid_reason="not_applicable" if valid else invalid_reason)
        path = self.results / "runs.csv"
        new = not path.exists()
        with path.open("a", newline="") as stream:
            writer = csv.DictWriter(stream, HEADER)
            if new:
                writer.writeheader()
            writer.writerow(row)

    def pilot(self, name, env):
        self.calls.append((name, env))
        self.write(name, env, **self.outcome(name, env))
        return self.read(name, env)


def latencies(p95, count=3500, mean=10, p50=2.05):
    return {cls: {"p95_ms": p95, "count": count, "mean_ms": mean, "p50_ms": p50} for cls in pb24.CLASSES}


class PB24Tests(unittest.TestCase):
    def lab(self, outcome):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        return FakeLab(Path(temporary.name), outcome)

    def test_clean_commit_checks_only_run_inputs(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)

            def git(*args):
                return subprocess.check_output(["git", *args], cwd=root, text=True).strip()

            git("init", "-q")
            gitignore = root / ".gitignore"
            gitignore.touch()
            tracked = root / "experiments" / "tracked"
            tracked.parent.mkdir()
            tracked.touch()
            git("add", ".gitignore", "experiments/tracked")
            git("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false",
                "-c", "core.hooksPath=/dev/null", "commit", "-qm", "initial")
            commit = git("rev-parse", "HEAD")
            gitignore.write_text("# Local settings\n")
            self.assertEqual(pb24.clean_commit(root), commit)
            tracked.write_text("dirty\n")
            with self.assertRaises(ValueError):
                pb24.clean_commit(root)
            tracked.write_text("")
            (tracked.parent / "untracked").touch()
            with self.assertRaises(ValueError):
                pb24.clean_commit(root)

    def test_first_pass_and_retry_combinations(self):
        for retry_results, expected in (((True, True), 200), ((True, False), 100),
                                        ((False, True), 100), ((False, False), 100)):
            with self.subTest(retry_results=retry_results):
                passes = dict(zip(("case-200-r2", "case-200-r3"), retry_results))
                records = self.lab(lambda name, env: {"successes": 10500 if
                                   name == "case-100" or passes.get(name, False) else 9000})
                with contextlib.redirect_stdout(io.StringIO()):
                    pb24.climb(records, "case", "io", "worker1", "a", 200, pb24.CONFIG)
                names = [name for name, _ in records.calls]
                self.assertEqual(names[:4], ["case-100", "case-200", "case-200-r2", "case-200-r3"])
                self.assertEqual(len(names), 7 if expected == 200 else 4)
                for _, env in records.calls:
                    self.assertEqual((env["MIX"], env["WEAK"], env["VUS"], env["TARGET"]),
                                     ("io", "a", "200", pb24.TARGETS["worker1"]))
                self.assertEqual(pb24.replay_climb(records, "case", "io", "worker1", "a")[0], expected)
                log = (records.results / "case-climb.log").read_text()
                self.assertIn("FAIL successes below 10000; success share below 99%", log)
                self.assertTrue(log.endswith(f"sustainable_rate={expected}\n"))
                with self.assertRaises(FileExistsError):
                    pb24.climb(records, "case", "io", "worker1", "a", 200, pb24.CONFIG)

    def test_knee_at_equal_above_and_missing(self):
        for p95 in (20, 20.01, None):
            with self.subTest(p95=p95):
                records = self.lab(lambda _, env: {"class_latency": (
                    latencies(p95 if env["RATE"] == "100" else 21) if p95 is not None else {})})
                limits = dict.fromkeys(pb24.CLASSES, Decimal("10"))
                with contextlib.redirect_stdout(io.StringIO()):
                    if p95 is None:
                        with self.assertRaisesRegex(ValueError, "missing light p95_ms"):
                            pb24.climb(records, "knee", "e04", "worker1", "none", 200, pb24.CONFIG, limits)
                        self.assertEqual(len(records.calls), 1)
                    else:
                        pb24.climb(records, "knee", "e04", "worker1", "none", 200, pb24.CONFIG, limits)
                        rate, _, _ = pb24.replay_climb(records, "knee", "e04", "worker1", "none", limits)
                        self.assertEqual(rate, 100 if p95 == 20 else 0)

    def campaign(self, *, dropped=False, other_commit=False, tie_below_default=False, terminal=None):
        capacities = {"pool-light": 600, "pool-e04": 400, "cost-light": 300, "cost-cpu": 200,
                      "cost-io": 400, "worker-none": 300, "worker-weak": 200, "knee": 100}
        terminal = dict(terminal or {})
        if dropped:
            terminal["cost-cpu"] = {"valid": False, "dropped": 250,
                                    "invalid_reason": "dropped share exceeds 1% (250 dropped, 10500 attempts)"}

        def outcome(name, env):
            scenario, rate = env["SCENARIO"].removeprefix("case-"), int(env["RATE"])
            if scenario == "knee":
                return {"class_latency": latencies(20 if rate == 100 else 21, mean=11)}
            if scenario in capacities:
                if rate > capacities[scenario]:
                    return {"successes": 9000, **terminal.get(scenario, {})}
                if name == "case-cost-cpu-200":
                    return {"valid": False, "successes": 50000}  # Two valid retries decide this rate.
            return {}

        records = self.lab(outcome)
        idle_name, idle_env = next(pb24.fixed_stage("idle", "case"))
        records.write(idle_name, idle_env, class_latency=latencies(10))
        for stage, group in pb24.CLIMBS.items():
            for suffix, mix, target, weak in group:
                with contextlib.redirect_stdout(io.StringIO()):
                    pb24.climb(records, f"case-{suffix}", mix, target, weak, 50 if target == "pool" else 200,
                               pb24.CONFIG, dict.fromkeys(pb24.CLASSES, Decimal(10)) if stage == "knee" else None)
        for name, env in pb24.fixed_stage("reference", "case"):
            records.write(name, env, class_latency=latencies(8, count=10500),
                          commit="different" if other_commit and env["MIX"] == "cpu" else "abc")
        for name, env in pb24.fixed_stage("lrt", "case", 200):
            seed, factor = int(env["SEED"]), env["PROXY_CONFIG"][-6:-5]
            offset = (4 if factor == "2" else 0) if tie_below_default else (4 if factor == "5" else 0)
            records.write(name, env, p95=seed + offset)
        return records

    def test_values_with_rounding_sources_and_tie(self):
        records = self.campaign()
        values = pb24.values(records, "case", {})
        self.assertEqual(values["rr_capacity"]["light"]["rate_rps"], 600)
        self.assertEqual(values["rr_capacity"]["e04"]["rate_rps"], 400)
        self.assertEqual({cls: unit["units"] for cls, unit in values["cost_units"].items()},
                         {"light": 1, "cpu": 2, "io": 1})
        self.assertEqual(values["cost_units"]["cpu"]["class"]["runs"], ["case-cost-cpu-200-r2", "case-cost-cpu-200-r3"])
        self.assertEqual(values["concurrent_capacity"]["units"], 1)
        self.assertEqual(values["concurrent_capacity"]["run"], "case-knee-100")
        self.assertEqual(values["concurrent_capacity"]["knee_runs"],
                         ["case-knee-200", "case-knee-200-r2", "case-knee-200-r3"])
        self.assertEqual(values["reference_latency"]["cpu"], {"ms": 2.1, "run": "case-reference-cpu"})
        self.assertEqual(values["lrt"]["factor"], 0.2)
        self.assertEqual(values["lrt"]["offered_rps"], 200)
        self.assertEqual(values["lrt"]["factors"]["0.2"]["spread_p95_ms"], 4)
        self.assertEqual(values["e05"]["offered_rps"], 560)
        self.assertEqual(pb24.round_half_up(Decimal("565"), "1E+1"), 570)
        self.assertTrue((records.results / "case-cost-cpu-200").is_dir())

    def test_lower_bound_requires_owner_decision(self):
        records = self.campaign(dropped=True)
        with self.assertRaisesRegex(ValueError, r"200 requests/s is a lower bound.*\"dropped\": 250.*\"worker1\": 0.5"):
            pb24.values(records, "case", {})
        choice = {"case-cost-cpu": "unsaturated"}
        with self.assertRaisesRegex(ValueError, "generator limited"):
            pb24.values(records, "case", choice)
        choice["case-cost-cpu"] = "saturated"
        result = pb24.values(records, "case", choice)
        self.assertEqual(result["cost_units"]["cpu"]["class"]["owner_saturation_decision"], "saturated")
        name = "case-cost-cpu-300-r2"
        path = records.results / name / "checks.json"
        checks = json.loads(path.read_text())
        checks["generator_cpu_peak_pct"] = 160.01
        path.write_text(json.dumps(checks))
        with self.assertRaisesRegex(ValueError, r"generator limited.*160.01"):
            pb24.values(records, "case", choice)

    def test_pool_drops_need_no_saturation_decision(self):
        drop = {"valid": False, "dropped": 250, "peak": 159,
                "invalid_reason": "dropped share exceeds 1% (250 dropped, 10500 attempts); k6 exit code 99"}
        records = self.campaign(terminal={"pool-light": drop, "pool-e04": drop})
        pool = pb24.values(records, "case", {})["rr_capacity"]
        self.assertEqual((pool["light"]["rate_rps"], pool["e04"]["rate_rps"]), (600, 400))
        self.assertEqual(pool["light"]["terminal_failures"][0]["invalid_reason"], drop["invalid_reason"])
        self.assertEqual(pb24.pool_e04(records, "case-pool-e04", {}), 200)

    def test_pool_generator_over_limit_is_a_lower_bound(self):
        over = {"valid": False, "peak": 160.01,
                "invalid_reason": "generator CPU peak 160.01% exceeds 160%; k6 exit code 99"}
        records = self.campaign(terminal={"pool-light": over, "pool-e04": over})
        with self.assertRaisesRegex(ValueError, r"case-pool-light: .*generator limited[\s\S]*case-pool-e04: .*generator limited"):
            pb24.values(records, "case", {})
        with self.assertRaisesRegex(ValueError, "case-pool-e04: .*generator limited"):
            pb24.pool_e04(records, "case-pool-e04", {})

    def test_knee_refuses_terminal_non_load_reasons_even_without_latency(self):
        sleep = "system entered sleep at 2026-11-30T09:40:23Z"
        mixed = "k6 exit code 99; generator CPU sample gap 12s exceeds 10s"
        unknown = "dropped share exceeds 1% (250 dropped, 10500 attempts) extra text"
        reasons = dict(zip(("knee-200", "knee-200-r2", "knee-200-r3"), (sleep, mixed, unknown)))
        records = self.lab(lambda name, _: {"valid": False, "invalid_reason": reasons[name]} if name in reasons
                           else {"class_latency": latencies(10)})
        idle = dict.fromkeys(pb24.CLASSES, Decimal("10"))
        with contextlib.redirect_stdout(io.StringIO()), self.assertRaises(ValueError) as live:
            pb24.climb(records, "knee", "e04", "worker1", "none", 200, pb24.CONFIG, idle)
        log = records.results / "knee-climb.log"
        self.assertTrue(log.read_text().endswith("sustainable_rate=unavailable\n"))
        with self.assertRaises(ValueError) as replay:
            pb24.replay_climb(records, "knee", "e04", "worker1", "none", idle)
        for error in (live.exception, replay.exception):
            self.assertIn("rerun under a new name", str(error))
            for name, reason in reasons.items():
                self.assertIn(f"{name}: {reason}", str(error))
                self.assertTrue((records.results / name / "checks.json").is_file())

    def test_non_load_invalid_final_step_refused_for_every_climb_family(self):
        cases = (
            ("pool", "light", "pool", "none", 50),
            ("cost", "cpu", "worker1", "none", 200),
            ("one-worker", "e04", "worker1", "a", 200),
            ("knee", "e04", "worker1", "none", 200),
        )
        for label, mix, target, weak, vus in cases:
            with self.subTest(climb=label):
                reason = "system entered sleep at 2026-11-30T09:40:23Z"
                records = self.lab(lambda _, env: {"valid": False, "invalid_reason": reason}
                                   if env["RATE"] == "200" else {})
                with contextlib.redirect_stdout(io.StringIO()), self.assertRaisesRegex(
                        ValueError, "rerun under a new name"):
                    pb24.climb(records, f"{label}-case", mix, target, weak, vus, pb24.CONFIG)
                self.assertTrue((records.results / f"{label}-case-200" / "checks.json").is_file())
                self.assertTrue((records.results / f"{label}-case-climb.log").read_text().endswith(
                    "sustainable_rate=unavailable\n"))

    def test_values_can_use_a_single_renamed_climb(self):
        records = self.campaign()
        with contextlib.redirect_stdout(io.StringIO()):
            records.outcome = lambda _, env: {"successes": 9000 if int(env["RATE"]) > 100 else 10500}
            pb24.climb(records, "retry-cost-cpu", "cpu", "worker1", "none", 200, pb24.CONFIG)
        output = io.StringIO()
        with patch.object(pb24, "ROOT", records.root), patch("sys.argv", [
            "pb24.py", "values", "--prefix", "case", "--climb-prefix", "cost-cpu=retry",
        ]), contextlib.redirect_stdout(output):
            self.assertEqual(pb24.main(), 0)
        values = json.loads(output.getvalue())
        self.assertEqual(values["cost_units"]["cpu"]["units"], 3)
        self.assertEqual(values["cost_units"]["cpu"]["class"]["runs"], ["retry-cost-cpu-100"])
        self.assertEqual(values["rr_capacity"]["e04"]["runs"], ["case-pool-e04-400"])

    def test_lrt_tie_requires_owner_if_default_is_slower(self):
        records = self.campaign(tie_below_default=True)
        with self.assertRaisesRegex(ValueError, r'LRT median P95s \(ms\) \{"0\.1": 3\.0, "0\.2": 7\.0, "0\.5": 3\.0\}'):
            pb24.values(records, "case", {})
        result = pb24.values(records, "case", {}, lrt_tie_choice="0.5")["lrt"]
        self.assertEqual((result["factor"], result["owner_tie_choice"], result["lrt_decay_factor"], result["confound"]),
                         (0.5, "0.5", 0.2, True))
        self.assertEqual(pb24.lrt_winner({key: {"median_p95_ms": n}
                                        for key, n in zip(pb24.FACTORS, (3, 5, 4))}, None), "0.1")

    def test_mixed_commits_and_invalid_sweep_refused(self):
        with self.assertRaisesRegex(ValueError, "case-reference-cpu: git_commit different differs"):
            pb24.values(self.campaign(other_commit=True), "case", {})
        records = self.campaign()
        path = records.results / "case-lrt-a1-s1" / "checks.json"
        checks = json.loads(path.read_text())
        checks["run_valid"] = False
        path.write_text(json.dumps(checks))
        csv_path = records.results / "runs.csv"
        csv_path.write_text("\n".join(line.replace(",true,", ",false,") if line.startswith("case-lrt-a1-s1,")
                                    else line for line in csv_path.read_text().splitlines()) + "\n")
        with self.assertRaisesRegex(ValueError, "case-lrt-a1-s1: need a valid run"):
            pb24.values(records, "case", {})
        self.assertTrue(path.is_file())

    def test_invalid_fixed_runs_never_contribute_to_derived_values(self):
        for name in ("case-idle", "case-reference-cpu", "case-lrt-a1-s1"):
            with self.subTest(run=name):
                records = self.campaign()
                folder = records.results / name
                checks_path = folder / "checks.json"
                checks = json.loads(checks_path.read_text())
                checks["run_valid"] = False
                checks_path.write_text(json.dumps(checks))
                rows_path = records.results / "runs.csv"
                with rows_path.open(newline="") as source:
                    rows = list(csv.DictReader(source))
                    fields = rows[0].keys()
                for row in rows:
                    if row["run_id"] == name:
                        row["run_valid"] = "false"
                with rows_path.open("w", newline="") as destination:
                    writer = csv.DictWriter(destination, fields)
                    writer.writeheader()
                    writer.writerows(rows)
                with self.assertRaisesRegex(ValueError, f"{name}: need a valid run"):
                    pb24.values(records, "case", {})
                self.assertTrue(checks_path.is_file())
                self.assertEqual(next(row for row in pb24.read_runs(rows_path)
                                      if row["run_id"] == name)["run_valid"], "false")

    def test_dry_run_prints_stages_without_running_and_refuses_existing(self):
        records = self.lab(lambda *_: {})
        command_output = io.StringIO()
        with contextlib.redirect_stdout(command_output):
            pb24.run_stage(records, "all", "case", {}, dry_run=True)
        text = command_output.getvalue()
        self.assertEqual(text.count("experiments/climb.sh"), 8)
        self.assertEqual(text.count("POLICY=lrt"), 15)
        self.assertEqual(text.count("RATE=20 DURATION=530s"), 4)
        self.assertIn("--mix cpu --target worker1 --weak none --vus 200", text)
        self.assertIn("--idle-run case-idle", text)
        self.assertFalse(records.calls)
        name, env = next(pb24.fixed_stage("reference", "case"))
        records.write(name, env)
        with patch.object(pb24, "clean_commit", return_value="abc"), self.assertRaises(FileExistsError):
            pb24.run_stage(records, "reference", "case", {}, dry_run=False)
        self.assertFalse(records.calls)


if __name__ == "__main__":
    unittest.main()
