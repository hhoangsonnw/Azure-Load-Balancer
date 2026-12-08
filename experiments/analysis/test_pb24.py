import contextlib
import csv
from decimal import Decimal
import hashlib
import io
import json
import os
from pathlib import Path
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import time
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


def config_digest(proxy, worker):
    payload = json.dumps({"proxy": proxy, "worker": worker}, sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(payload.encode()).hexdigest()


def init_identity_repo(root):
    subprocess.run(["git", "init", "-q"], cwd=root, check=True)
    subprocess.run(["git", "-c", "user.name=Test", "-c", "user.email=test@example.com",
                    "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null",
                    "commit", "--allow-empty", "-qm", "initial"], cwd=root, check=True)


class FakeLab(pb24.Records):
    def __init__(self, root, outcome):
        super().__init__(root)
        self.results.mkdir(parents=True)
        self.outcome = outcome
        self.calls = []

    def config(self, path):
        file = self.root / path
        if not file.exists():
            file.parent.mkdir(parents=True, exist_ok=True)
            factor = Path(path).stem.removeprefix("proxy-lrt-") if path.startswith("config/pb24/") else "0.2"
            value = {"light_bytes": 1024} if path == "config/worker.json" else {"lrt_ewma_alpha": float(factor)}
            file.write_text(json.dumps(value))
        return json.loads(file.read_text())

    def current_config_hash(self, paths):
        return config_digest(*(self.config(path) for path in paths))

    def write(self, name, env, *, valid=True, attempts=10500, successes=10500, dropped=0,
              peak=160, p95=2, class_latency=None, commit="abc", invalid_reason="invalid test run", console=None,
              worker1_cores=None):
        folder = self.results / name
        folder.mkdir()
        config_hash = config_digest(self.config(env["PROXY_CONFIG"]), self.config(env["WORKER_CONFIG"]))
        (folder / "env.json").write_text(json.dumps({
            "git_commit": commit, "config_hash": config_hash, "name": name, "scenario": env["SCENARIO"],
            "load": {key: env[setting] for setting, key in LOAD_KEYS.items()},
        }))
        checks = {
            "run_valid": valid, "class_latency": class_latency or {},
            "generator_cpu_peak_pct": peak, "generator_cpu_limit_pct": 160,
            "worker_cpu_cores": {"worker1": worker1_cores, "worker2": 0.2, "worker3": 0.2},
        }
        (folder / "checks.json").write_text(json.dumps(checks))
        (folder / "k6.log").write_text("measure_start\n" if console is None else console)
        row = dict.fromkeys(HEADER, "not_applicable")
        row.update(run_id=name, git_commit=commit, config_hash=config_hash, run_valid=str(valid).lower(), offered_rps=env["RATE"],
                   scenario=env["SCENARIO"], seed=env["SEED"], policy=env["POLICY"],
                   attempts=attempts, successes=successes, dropped=dropped, p95_ms=p95,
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

    def update_row(self, records, name, **fields):
        path = records.results / "runs.csv"
        with path.open(newline="") as stream:
            rows = list(csv.DictReader(stream))
        next(row for row in rows if row["run_id"] == name).update(fields)
        with path.open("w", newline="") as stream:
            writer = csv.DictWriter(stream, HEADER)
            writer.writeheader()
            writer.writerows(rows)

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
                self.assertEqual(names, [
                    "case-100", "case-1100", "case-1100-r2", "case-1100-r3",
                    "case-200", "case-200-r2", "case-200-r3",
                ] + (["case-300", "case-300-r2", "case-300-r3"] if expected == 200 else []))
                for _, env in records.calls:
                    self.assertEqual((env["MIX"], env["WEAK"], env["VUS"], env["TARGET"]),
                                     ("io", "a", "200", pb24.TARGETS["worker1"]))
                self.assertEqual(pb24.replay_climb(records, "case", "io", "worker1", "a")[0], expected)
                log = (records.results / "case-climb.log").read_text()
                self.assertIn("FAIL successes below 10000; success share below 99%", log)
                self.assertTrue(log.endswith(f"sustainable_rate={expected}\n"))
                with self.assertRaises(FileExistsError):
                    pb24.climb(records, "case", "io", "worker1", "a", 200, pb24.CONFIG)

    def test_coarse_then_fine_capacity_boundaries(self):
        for capacity in (0, 100, 1000, 1100, 2000, 13000):
            with self.subTest(capacity=capacity):
                records = self.lab(lambda _, env: {"successes": 10500 if int(env["RATE"]) <= capacity else 9000})
                with contextlib.redirect_stdout(io.StringIO()):
                    pb24.climb(records, "boundary", "light", "pool", "none", 50, pb24.CONFIG)
                names = [name for name, _ in records.calls]
                self.assertEqual(len(names), len(set(names)))
                self.assertEqual(pb24.replay_climb(records, "boundary", "light", "pool", "none")[0], capacity)

    def test_transient_failure_at_coarse_step_retries_then_continues(self):
        records = self.lab(lambda name, env: {"successes":
                           9000 if name == "transient-1100" or int(env["RATE"]) > 2000 else 10500})
        with contextlib.redirect_stdout(io.StringIO()):
            pb24.climb(records, "transient", "light", "pool", "none", 50, pb24.CONFIG)
        names = [name for name, _ in records.calls]
        self.assertEqual(names[:5], ["transient-100", "transient-1100", "transient-1100-r2",
                                    "transient-1100-r3", "transient-2100"])
        self.assertEqual(len(names), len(set(names)))
        self.assertEqual(pb24.replay_climb(records, "transient", "light", "pool", "none")[0], 2000)

    def test_all_fine_steps_pass_below_failed_coarse_rate(self):
        records = self.lab(lambda _, env: {"successes": 9000 if env["RATE"] == "2100" else 10500})
        with contextlib.redirect_stdout(io.StringIO()):
            pb24.climb(records, "ceiling", "light", "pool", "none", 50, pb24.CONFIG)
        self.assertEqual([int(env["RATE"]) for _, env in records.calls],
                         [100, 1100, 2100, 2100, 2100, *range(1200, 2100, 100)])
        rate, passing, final = pb24.replay_climb(records, "ceiling", "light", "pool", "none")
        self.assertEqual((rate, [run.name for run in passing]), (2000, ["ceiling-2000"]))
        self.assertEqual([run.name for run, _, _ in final], list(pb24.attempts_for("ceiling", 2100)))

        log = records.results / "ceiling-climb.log"
        original = log.read_text()
        for skipped in ("ceiling-1100 ", "ceiling-1300 ", "ceiling-2000 "):
            with self.subTest(skipped=skipped):
                log.write_text("".join(line for line in original.splitlines(keepends=True) if skipped not in line))
                with self.assertRaisesRegex(ValueError, "incomplete climb"):
                    pb24.replay_climb(records, "ceiling", "light", "pool", "none")

        lines = original.splitlines()
        first_coarse = next(i for i, line in enumerate(lines) if line.startswith("run_id=ceiling-1100 "))
        next_coarse = next(i for i, line in enumerate(lines) if line.startswith("run_id=ceiling-2100 "))
        lines[first_coarse], lines[next_coarse] = lines[next_coarse], lines[first_coarse]
        log.write_text("\n".join(lines) + "\n")
        with self.assertRaises(ValueError):
            pb24.replay_climb(records, "ceiling", "light", "pool", "none")

        log.write_text(original.replace("sustainable_rate=", "run_id=ceiling-2000 rate=2000 duration=60s PASS criteria met\nsustainable_rate="))
        with self.assertRaises(ValueError):
            pb24.replay_climb(records, "ceiling", "light", "pool", "none")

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

    def test_knee_found_in_fine_phase(self):
        limits = dict.fromkeys(pb24.CLASSES, Decimal("10"))
        records = self.lab(lambda _, env: {"class_latency": latencies(
            20 if int(env["RATE"]) <= 200 else 21)})
        with contextlib.redirect_stdout(io.StringIO()):
            pb24.climb(records, "fine-knee", "e04", "worker1", "none", 200, pb24.CONFIG, limits)
        self.assertEqual([int(env["RATE"]) for _, env in records.calls],
                         [100, 1100, 1100, 1100, 200, 300, 300, 300])
        rate, _, final = pb24.replay_climb(records, "fine-knee", "e04", "worker1", "none", limits)
        self.assertEqual(rate, 200)
        self.assertEqual([run.name for run, _, _ in final], list(pb24.attempts_for("fine-knee", 300)))

    def test_interrupted_climb_keeps_archive_and_rejects_replay(self):
        for status in (130, -9):
            with self.subTest(status=status):
                lab = self.lab(lambda *_: {})
                records = pb24.Records(lab.root)
                records.commit = "abc"
                name = "interrupted"

                def launch(args, *, cwd, env):
                    attempt = args[-1]
                    if attempt.endswith("-100"):
                        lab.write(attempt, env)
                        return 0, None
                    (lab.results / attempt).mkdir()
                    (lab.results / attempt / "k6.log").write_text("measure_start\n")
                    return status, None

                with (patch.object(pb24, "wait_for_host"), patch.object(pb24, "clean_commit", return_value="abc"),
                      patch.object(pb24, "wait_for_pilot", side_effect=launch),
                      contextlib.redirect_stdout(io.StringIO()), self.assertRaises(SystemExit) as stop):
                    pb24.climb(records, name, "light", "pool", "none", 50, pb24.CONFIG)
                self.assertEqual(stop.exception.code, 130 if status == 130 else 137)
                log = records.results / f"{name}-climb.log"
                original = log.read_text()
                self.assertTrue(original.endswith("sustainable_rate=unavailable\n"))
                with self.assertRaisesRegex(ValueError, "incomplete or malformed climb log"):
                    pb24.replay_climb(records, name, "light", "pool", "none")
                with self.assertRaises(FileExistsError):
                    pb24.climb(records, name, "light", "pool", "none", 50, pb24.CONFIG)
                self.assertEqual(log.read_text(), original)
                self.assertEqual((lab.results / "interrupted-1100" / "k6.log").read_text(), "measure_start\n")

    def test_process_group_sigint_waits_for_pilot_cleanup(self):
        cases = (("process-group", signal.SIGINT, 130), ("driver-only", signal.SIGTERM, 143))
        for delivery, signum, expected in cases:
            with self.subTest(delivery=delivery), tempfile.TemporaryDirectory() as folder:
                root = Path(folder)
                init_identity_repo(root)
                results = root / pb24.RESULTS
                results.mkdir(parents=True)
                pilot = root / "pilot.py"
                pilot.write_text(
                    "from pathlib import Path\n"
                    "import os, signal, sys, time\n"
                    "results = Path(os.environ['RESULTS'])\n"
                    "lock = results / '.pilot-lock'\n"
                    "def cleanup(*_):\n"
                    "    time.sleep(0.6)\n"
                    "    (results / 'runs.csv').write_text('run_id\\n' + sys.argv[1] + '\\n')\n"
                    "    lock.rmdir()\n"
                    "    sys.exit(0)\n"
                    "signal.signal(signal.SIGINT, cleanup)\n"
                    "signal.signal(signal.SIGTERM, cleanup)\n"
                    "lock.mkdir()\n"
                    "time.sleep(12)\n"
                )
                driver = (
                    f"import sys; sys.path.insert(0, {str(Path(pb24.__file__).parent)!r}); "
                    f"import pb24; from pathlib import Path; pb24.ROOT = Path({str(root)!r}); "
                    "pb24.host_ready = lambda: (True, 'ready'); sys.exit(pb24.main())"
                )
                with subprocess.Popen(
                    [sys.executable, "-c", driver, "run", "idle", "--prefix", "signal"],
                    cwd=root, env=dict(os.environ, PILOT_COMMAND=shlex.join([sys.executable, str(pilot)])),
                    start_new_session=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                ) as child:
                    lock = results / ".pilot-lock"
                    deadline = time.monotonic() + 5
                    while not lock.exists() and child.poll() is None and time.monotonic() < deadline:
                        time.sleep(0.02)
                    self.assertTrue(lock.exists(), "pilot did not create its lock before signal")
                    if delivery == "process-group":
                        os.killpg(child.pid, signum)
                    else:
                        child.send_signal(signum)
                    output, _ = child.communicate(timeout=8)
                    self.assertEqual(child.returncode, expected, output)
                self.assertEqual((results / "runs.csv").read_text(), "run_id\nsignal-idle\n")
                self.assertFalse(lock.exists())

    def test_hand_edited_sustainable_rate_or_verdict_is_refused(self):
        records = self.lab(lambda _, env: {"successes": 10500 if env["RATE"] == "100" else 9000})
        with contextlib.redirect_stdout(io.StringIO()):
            pb24.climb(records, "edited", "light", "pool", "none", 50, pb24.CONFIG)
        log = records.results / "edited-climb.log"
        original = log.read_text()
        for text, diagnostic in (
            (original.replace("sustainable_rate=100", "sustainable_rate=200"), "inconsistent sustainable_rate"),
            (original.replace("sustainable_rate=100", "sustainable_rate=none"), "inconsistent sustainable_rate"),
            (original.replace("200 duration=60s FAIL", "200 duration=60s PASS", 1), "disagrees with climb verdict"),
        ):
            with self.subTest(diagnostic=diagnostic):
                log.write_text(text)
                with self.assertRaisesRegex(ValueError, diagnostic):
                    pb24.replay_climb(records, "edited", "light", "pool", "none")

    def test_host_transport_errors_cannot_end_a_capacity_climb(self):
        for valid, successes, reason in ((True, 11820, "not_applicable"), (False, 9000, "k6 exit code 99")):
            with self.subTest(valid=valid, successes=successes):
                console = "measure_start\nRequest Failed\ndial tcp: network is unreachable\n"
                records = self.lab(lambda _, env: {} if env["RATE"] == "100" else {
                    "valid": valid, "attempts": 12000, "successes": successes,
                    "invalid_reason": reason, "console": console,
                })
                output = io.StringIO()
                with contextlib.redirect_stdout(output):
                    try:
                        pb24.climb(records, "transport", "light", "pool", "none", 50, pb24.CONFIG)
                    except ValueError as error:
                        self.assertRegex(str(error), "non-load|host|transport")
                    else:
                        self.fail(f"host network outage ended the climb with {output.getvalue().splitlines()[-1]}")

    def test_real_k6_raw_log_exposes_host_network_error(self):
        image = "grafana/k6:2.4.0"
        docker = shutil.which("docker")
        if docker is None or subprocess.run([docker, "image", "inspect", image], capture_output=True,
                                             timeout=10).returncode:
            self.skipTest(f"requires local {image} image")
        script = pb24.ROOT / "experiments/k6/pilot.js"
        with tempfile.TemporaryDirectory() as folder:
            log = Path(folder) / "k6.log"
            with log.open("w") as output:
                subprocess.run([
                    docker, "run", "--rm", "--network", "none", "--pull=never", "-v", f"{script}:/pilot.js:ro",
                    image, "run", "--quiet", "--no-usage-report", "--log-format=raw", "-e", "TARGET=http://192.0.2.1",
                    "-e", "RATE=10", "-e", "VUS=1", "-e", "WARMUP=1s", "-e", "DURATION=1s",
                    "-e", "MIN_SUCCESS=0", "/pilot.js",
                ], stdout=output, stderr=subprocess.STDOUT, check=True, timeout=20)
            console = log.read_text()
        self.assertIn("measure_start", console)
        details = pb24.HOST_NETWORK_ERROR.findall(console)
        self.assertTrue(1 <= len(details) <= 2, console)  # Two scenarios, one VU each.
        self.assertGreater(console.count("Request Failed"), len(details))
        records = self.lab(lambda *_: {"successes": 0, "console": console})
        with contextlib.redirect_stdout(io.StringIO()), self.assertRaises(ValueError) as refused:
            pb24.climb(records, "transport", "light", "pool", "none", 50, pb24.CONFIG)
        self.assertIn(f"transport-100: host network error ({details[0]})", str(refused.exception))

    def write_cost_run(self, records, mix, block, *, prefix="case", rate=150, retry="", **outcome):
        stage = "cpucost" if rate == 150 else "cpurate"
        scenario = f"{prefix}-{stage}-{mix}"
        name = f"{scenario}-b{block}{retry}"
        env = pb24.pilot_env(scenario, rate, 120, mix, "worker1", "none", 50, pb24.CONFIG, block)
        records.write(name, env, **({"attempts": rate * 120, "successes": rate * 120} | outcome))
        cores = ({"light": 0.045, "cpu": (0.085, 0.097, 0.105, 0.113, 0.125)[block - 1], "io": 0.025}
                 if rate == 150 else {"light": 0.105, "io": 0.205, "e04": 0.755})
        (records.results / name / "workers.json").write_text(json.dumps({
            "worker1": {"cpu_cores": cores[mix], "throttled_periods": 0},
            "worker2": {"cpu_cores": 0.004}, "worker3": {"cpu_cores": 0.006},
        }))
        return name

    def campaign(self, *, other_commit=False, tie_below_default=False, terminal=None, pool_e04=700):
        capacities = {"pool-light": 600, "pool-e04": pool_e04, "worker-none": 300, "worker-weak": 200, "knee": 100}
        terminal = dict(terminal or {})

        def outcome(name, env):
            scenario, rate = env["SCENARIO"].removeprefix("case-"), int(env["RATE"])
            if scenario == "knee":
                if rate > 100 or name == "case-knee-100":
                    return {"class_latency": latencies(21), **terminal.get(name, terminal.get(scenario, {}))}
                return {"class_latency": latencies(20, mean=13 if name.endswith("-r2") else 9)}
            if scenario in capacities:
                if rate > capacities[scenario]:
                    return {"successes": 9000, "worker1_cores": 0.475 if env["WEAK"] == "a" else 0.95,
                            **terminal.get(name, terminal.get(scenario, {}))}
                if name == "case-worker-weak-200":
                    return {"valid": False, "successes": 50000}  # Two valid retries decide this rate.
            return {}

        records = self.lab(outcome)
        idle_name, idle_env = next(pb24.fixed_stage("idle", "case"))
        records.write(idle_name, idle_env, class_latency=latencies(10))
        for stage, group in pb24.CLIMBS.items():
            for suffix, mix, target, weak in group:
                with contextlib.redirect_stdout(io.StringIO()):
                    pb24.climb(records, f"case-{suffix}", mix, target, weak, 50 if target == "pool" else 200,
                               pb24.CONFIG, dict.fromkeys(pb24.CLASSES, Decimal(10)) if stage == "knee" else None,
                               idle_name=idle_name if stage == "knee" else None)
        for name, env in pb24.fixed_stage("reference", "case"):
            records.write(name, env, class_latency=latencies(
                8, count=10500, p50={"light": 2.04, "cpu": 6.05, "io": 20.15}[env["MIX"]]),
                          commit="different" if other_commit and env["MIX"] == "cpu" else "abc")
        for name, env in pb24.fixed_stage("lrt", "case", pool_e04 // 4):
            seed, factor = int(env["SEED"]), env["PROXY_CONFIG"][-6:-5]
            offset = (4 if factor == "2" else 0) if tie_below_default else (4 if factor == "5" else 0)
            count = int(env["RATE"]) * 60
            records.write(name, env, attempts=count, successes=count, p95=seed + offset,
                          class_latency=latencies(8, count=count // 3))
        for block in range(1, 6):
            for mix in pb24.CLASSES:
                self.write_cost_run(records, mix, block)
        return records

    def test_values_with_rounding_sources_and_tie(self):
        records = self.campaign()
        values = pb24.values(records, "case", {})
        self.assertEqual(values["rr_capacity"]["light"]["rate_rps"], 600)
        self.assertEqual(values["rr_capacity"]["e04"]["rate_rps"], 700)
        self.assertEqual({cls: unit["units"] for cls, unit in values["cost_units"].items()},
                         {"light": 1, "cpu": 3, "io": 1})
        cpu = values["cost_units"]["cpu"]
        self.assertEqual([run["run_id"] for run in cpu["runs"]], [f"case-cpucost-cpu-b{i}" for i in range(1, 6)])
        self.assertEqual(cpu["block_ratios"], [Decimal(n) for n in ("2", "2.3", "2.5", "2.7", "3")])
        self.assertEqual((cpu["min_ratio"], cpu["max_ratio"]), (2, 3))
        self.assertEqual(cpu["runs"][0]["background_cores"], Decimal("0.005"))
        self.assertEqual(cpu["runs"][0]["cpu_seconds_per_request"], Decimal("0.08") / 150)
        self.assertNotIn("cpu_rate_check", values)
        self.assertEqual(values["concurrent_capacity"]["units"], 2)
        self.assertEqual(values["concurrent_capacity"]["runs"], ["case-knee-100-r2", "case-knee-100-r3"])
        self.assertEqual(values["concurrent_capacity"]["knee_runs"],
                         ["case-knee-200", "case-knee-200-r2", "case-knee-200-r3"])
        self.assertEqual(values["reference_latency"]["cpu"], {"ms": 6.1, "run": "case-reference-cpu"})
        self.assertEqual(values["ignore_request_class"], {
            "cost_units": dict.fromkeys(pb24.CLASSES, 10), "capacity_units": 11,
            "reference_latency_ms": dict.fromkeys(pb24.CLASSES, 4.6),
        })
        self.assertEqual(values["lrt"]["factor"], 0.2)
        self.assertEqual(values["lrt"]["offered_rps"], 175)
        self.assertEqual(values["lrt"]["factors"]["0.2"]["spread_p95_ms"], 4)
        self.assertEqual(values["e05"]["offered_rps"], 560)
        self.assertEqual(pb24.round_half_up(Decimal("565"), "1E+1"), 570)
        self.assertEqual(values["e05"]["weak"]["runs"], ["case-worker-weak-200-r2", "case-worker-weak-200-r3"])

    def test_capacity_averages_passing_runs_before_rounding_either_result(self):
        records = self.campaign()
        # At 100 req/s, 4,400/3,300/3,300 successes over 110 s give rates of 40/30/30.
        # Full HALB per-run values are 1.40 and 1.50. Class-agnostic values are 10.40 and 10.50.
        passing = ["case-knee-100-r2", "case-knee-100-r3"]
        for name, means in zip(passing, ((14, 6, 10), (13.125, 7.5, 10))):
            path = records.results / name / "checks.json"
            checks = json.loads(path.read_text())
            for cls, count, mean in zip(pb24.CLASSES, (4400, 3300, 3300), means):
                checks["class_latency"][cls].update(count=count, mean_ms=mean)
            path.write_text(json.dumps(checks))
            self.update_row(records, name, attempts=11000, successes=11000)
        result = pb24.values(records, "case", {})
        self.assertEqual(result["concurrent_capacity"]["runs"], passing)
        self.assertEqual(result["concurrent_capacity"]["units"], 1)
        self.assertEqual(result["ignore_request_class"]["capacity_units"], 10)

    def test_capacity_rejects_numeric_strings_in_class_telemetry(self):
        records = self.campaign()
        path = records.results / "case-knee-100-r2" / "checks.json"
        original = path.read_text()
        for field, value in (("count", "3500"), ("mean_ms", "0"), ("count", True), ("mean_ms", False)):
            with self.subTest(field=field, value=value):
                checks = json.loads(original)
                checks["class_latency"]["light"][field] = value
                path.write_text(json.dumps(checks))
                with self.assertRaises(ValueError):
                    pb24.values(records, "case", {})

    def test_e05_checks_only_failing_terminal_runs_and_accepts_boundary_with_drops(self):
        dropped = {"valid": False, "dropped": 250,
                   "invalid_reason": "dropped share exceeds 1% (250 dropped, 10500 attempts)"}
        records = self.campaign(terminal={
            "worker-none": dropped, "worker-weak": dropped,
            "case-worker-none-400-r2": {"successes": 10500, "peak": 161, "worker1_cores": 0.1},
            "case-worker-none-1100-r2": {"worker1_cores": 0.1},
        })
        result = pb24.values(records, "case", {})["e05"]
        self.assertEqual(result["offered_rps"], 560)
        self.assertEqual(len(result["unweakened"]["terminal_failures"]), 2)
        self.assertEqual(result["weak"]["terminal_failures"][0]["dropped"], 250)

    def test_e05_refuses_each_missing_or_out_of_bounds_cpu_sample(self):
        for name, field, cpu in (
            ("worker-none-400-r2", "worker_cpu_cores", {"worker1": 0.94999}),
            ("worker-weak-300-r2", "worker_cpu_cores", {"worker1": 0.47499}),
            ("worker-none-400-r3", "worker_cpu_cores", {}),
            ("worker-weak-300-r3", "generator_cpu_peak_pct", 160.01),
            ("worker-weak-300-r3", "generator_cpu_peak_pct", None),
            ("worker-none-400-r2", "generator_cpu_limit_pct", None),
            ("worker-none-400-r2", "generator_cpu_peak_pct", float("nan")),
            ("worker-none-400-r2", "generator_cpu_peak_pct", "160"),
            ("worker-none-400-r2", "generator_cpu_peak_pct", -1),
            ("worker-weak-300-r2", "worker_cpu_cores", {"worker1": 10**309}),
            ("worker-weak-300-r2", "generator_cpu_limit_pct", 10**309),
        ):
            with self.subTest(name=name, field=field, cpu=cpu):
                records = self.campaign()
                path = records.results / f"case-{name}" / "checks.json"
                checks = json.loads(path.read_text())
                checks[field] = cpu
                path.write_text(json.dumps(checks))
                climb = "-".join(name.split("-")[:2])
                with self.assertRaisesRegex(ValueError, f"case-{climb}: .*lower bound.*case-{name}"):
                    pb24.values(records, "case", {f"case-{climb}": "saturated"})

    def test_worker_climb_reports_quoted_generator_cpu_as_malformed(self):
        records = self.campaign(terminal={"case-worker-none-400": {"peak": "170"}})
        with self.assertRaisesRegex(ValueError, "case-worker-none-400: malformed CPU telemetry"):
            pb24.values(records, "case", {})

    def test_cpu_cost_prefix_replays_retries_and_requires_every_block_and_class(self):
        records = self.campaign()
        for block in range(1, 6):
            for mix in pb24.CLASSES:
                if (mix, block) != ("cpu", 5):
                    self.write_cost_run(records, mix, block, prefix="retry")
        self.write_cost_run(records, "cpu", 5, prefix="retry", retry="-r3")
        with self.assertRaisesRegex(ValueError, r"retry-cpucost-cpu-b5: .*missing"):
            pb24.values(records, "case", {}, stage_prefixes={"cpucost": "retry"})
        self.write_cost_run(records, "cpu", 5, prefix="retry", valid=False)
        self.write_cost_run(records, "cpu", 5, prefix="retry", retry="-r2", successes=17999)
        self.write_cost_run(records, "cpu", 4, prefix="retry", retry="-r2", successes=17999)
        with (patch.object(pb24, "Records", return_value=records), patch("sys.argv", [
            "pb24.py", "values", "--prefix", "case", "--stage-prefix", "cpucost=retry",
        ]), contextlib.redirect_stdout(io.StringIO()) as output):
            self.assertEqual(pb24.main(), 0)
        result = json.loads(output.getvalue())
        runs = result["cost_units"]["cpu"]["runs"]
        self.assertEqual(runs[3]["run_id"], "retry-cpucost-cpu-b4")
        self.assertEqual(runs[4]["run_id"], "retry-cpucost-cpu-b5-r3")
        self.assertEqual([attempt["run_id"] for attempt in runs[4]["rejected"]],
                         ["retry-cpucost-cpu-b5", "retry-cpucost-cpu-b5-r2"])

    def test_cpu_cost_rejects_a_duplicated_required_run(self):
        records = self.campaign()
        name = "case-cpucost-io-b5"
        path = records.results / "runs.csv"
        duplicate = next(line for line in path.read_text().splitlines() if line.startswith(f"{name},"))
        with path.open("a") as stream:
            stream.write(duplicate + "\n")
        with self.assertRaisesRegex(ValueError, f"{name}: expected one CSV row, found 2"):
            pb24.values(records, "case", {})

    def test_cpu_cost_third_rejection_cannot_be_rescued_by_a_fourth_attempt(self):
        records = self.campaign()
        name = "case-cpucost-cpu-b5"
        for retry in ("-r2", "-r3"):
            self.write_cost_run(records, "cpu", 5, retry=retry, attempts=18001)
        self.update_row(records, name, attempts=18001)
        self.write_cost_run(records, "cpu", 5, retry="-r4")
        with self.assertRaisesRegex(ValueError, f"{name}: third rejection; stage yields no value"):
            pb24.values(records, "case", {})

    def test_cpu_cost_recomputes_success_and_cpu_acceptance(self):
        missing = object()
        for field, value, diagnostic in (
            ("run_valid", False, "invalid"),
            ("attempts", 18001, "failed requests"),
            ("successes", 18181, "within 1%"),
            ("successes", 9999, "within 1%"),
            ("throttled_periods", 1, "throttled"),
            ("throttled_periods", missing, "throttled"),
            ("worker1", 0.70001, "above 0.7"),
            ("worker1", 10**309, "invalid values"),
            ("worker2", missing, "missing CPU"),
            ("worker2", None, "missing CPU"),
            ("worker2", float("nan"), "missing CPU"),
            ("worker2", "0.004", "missing CPU"),
            ("worker2", -0.004, "missing CPU"),
            ("worker3", 0.05, "below 5 times background"),
        ):
            with self.subTest(field=field, value=value):
                records = self.campaign()
                for retry in ("", "-r2", "-r3"):
                    name = "case-cpucost-light-b5"
                    if retry:
                        name = self.write_cost_run(records, "light", 5, retry=retry)
                    folder = records.results / name
                    if field == "run_valid":
                        path = folder / "checks.json"
                        path.write_text(json.dumps(json.loads(path.read_text()) | {"run_valid": value}))
                        self.update_row(records, name, run_valid="false")
                    elif field in ("successes", "attempts"):
                        row = dict.fromkeys(("successes", "attempts") if field == "successes" else (field,), value)
                        self.update_row(records, name, **row)
                    else:
                        path = folder / "workers.json"
                        workers = json.loads(path.read_text())
                        worker, sample = (("worker1", field) if field == "throttled_periods" else (field, "cpu_cores"))
                        if value is missing:
                            del workers[worker][sample]
                        else:
                            workers[worker][sample] = value
                        path.write_text(json.dumps(workers))
                with self.assertRaisesRegex(ValueError, f"case-cpucost-light-b5: .*{diagnostic}"):
                    pb24.values(records, "case", {})

    def test_cpu_cost_requires_reviewed_load_and_matching_config_and_commit(self):
        for field, value in (("rate_per_s", 151), ("duration", "60s"), ("vus", 200), ("seed", 4),
                             ("target", "http://proxy:8080"), ("config_hash", "changed"), ("git_commit", "different")):
            with self.subTest(field=field):
                records = self.campaign()
                name = "case-cpucost-light-b5"
                path = records.results / name / "env.json"
                env = json.loads(path.read_text())
                if field in env:
                    env[field] = value
                    self.update_row(records, name, **{field: value})
                    diagnostic = "recorded config_hash differs" if field == "config_hash" else "git_commit different differs"
                else:
                    env["load"][field] = value
                    diagnostic = "recorded load differs"
                path.write_text(json.dumps(env))
                with self.assertRaisesRegex(ValueError, f"{name}: {diagnostic}"):
                    pb24.values(records, "case", {})

    def test_cpu_rate_checks_are_optional_and_leave_costs_unchanged(self):
        records = self.campaign()
        expected = pb24.values(records, "case", {})["cost_units"]
        self.write_cost_run(records, "light", 1, rate=1000)
        partial = pb24.values(records, "case", {})
        self.assertEqual(partial["cost_units"], expected)
        self.assertIn("missing", partial["cpu_rate_check"]["incomplete"][0])
        for block in range(1, 4):
            for mix in ("light", "io", "e04"):
                if (mix, block) != ("light", 1):
                    self.write_cost_run(records, mix, block, rate=1000)
        result = pb24.values(records, "case", {})
        self.assertEqual(result["cost_units"], expected)
        check = result["cpu_rate_check"]
        self.assertEqual(len(check["blocks"]), 3)
        first = check["blocks"][0]
        self.assertAlmostEqual(first["cpu_150_to_light_1000"], Decimal(16) / 3)
        self.assertEqual(first["io_to_light_1000"], 2)
        self.assertEqual(first["implied_cpu_seconds_per_request"], Decimal("0.0033"))
        name = "case-cpurate-e04-b1"
        path = records.results / name / "env.json"
        path.write_text(json.dumps(json.loads(path.read_text()) | {"git_commit": "different"}))
        self.update_row(records, name, git_commit="different")
        result = pb24.values(records, "case", {})
        self.assertEqual(result["cost_units"], expected)
        self.assertIn("git_commit different differs", result["cpu_rate_check"]["incomplete"][0])
        self.assertNotIn("implied_cpu_seconds_per_request", result["cpu_rate_check"]["blocks"][0])

    def test_pool_drops_need_no_saturation_decision(self):
        drop = {"valid": False, "dropped": 250, "peak": 159,
                "invalid_reason": "dropped share exceeds 1% (250 dropped, 10500 attempts); k6 exit code 99"}
        records = self.campaign(terminal={"pool-light": drop, "pool-e04": drop})
        pool = pb24.values(records, "case", {})["rr_capacity"]
        self.assertEqual((pool["light"]["rate_rps"], pool["e04"]["rate_rps"]), (600, 700))
        self.assertEqual(pool["light"]["terminal_failures"][0]["invalid_reason"], drop["invalid_reason"])
        self.assertEqual(pb24.pool_e04(records, "case-pool-e04", {}), 175)

    def test_pool_generator_over_limit_is_a_lower_bound(self):
        over = {"valid": False, "peak": 160.01,
                "invalid_reason": "generator CPU peak 160.01% exceeds 160%; k6 exit code 99"}
        records = self.campaign(terminal={"pool-light": over, "pool-e04": over})
        with self.assertRaisesRegex(ValueError, r"case-pool-light: .*generator limited[\s\S]*case-pool-e04: .*generator limited"):
            pb24.values(records, "case", {})
        with self.assertRaisesRegex(ValueError, "case-pool-e04: .*generator limited"):
            pb24.pool_e04(records, "case-pool-e04", {})

    def test_pool_rejects_cpu_evidence_too_large_for_a_float(self):
        records = self.campaign()
        name = "case-pool-e04-800"
        path = records.results / name / "checks.json"
        original = path.read_text()
        for field, value in (("worker_cpu_cores", {"worker2": 10**309}),
                             ("generator_cpu_peak_pct", 10**309), ("generator_cpu_limit_pct", 10**309)):
            with self.subTest(field=field):
                checks = json.loads(original)
                checks[field] = value
                path.write_text(json.dumps(checks))
                with self.assertRaisesRegex(ValueError, f"{name}: malformed CPU telemetry"):
                    pb24.pool_e04(records, "case-pool-e04", {})

    def test_pool_rejects_malformed_cpu_telemetry(self):
        records = self.campaign()
        name = "case-pool-e04-800"
        path = records.results / name / "checks.json"
        original = json.loads(path.read_text())
        for field, value in (
            ("generator_cpu_peak_pct", "170"),
            ("generator_cpu_limit_pct", "159"),
            ("generator_cpu_peak_pct", True),
            ("worker_cpu_cores", {"worker2": "0.2"}),
            ("worker_cpu_cores", {"worker2": False}),
            ("worker_cpu_cores", "unknown"),
            ("worker_cpu_cores", []),
        ):
            with self.subTest(field=field, value=value):
                path.write_text(json.dumps(original | {field: value}))
                with self.assertRaisesRegex(ValueError, f"{name}: malformed CPU telemetry"):
                    pb24.pool_e04(records, "case-pool-e04", {})

    def test_pool_preserves_unavailable_and_null_cpu_telemetry(self):
        records = self.campaign()
        path = records.results / "case-pool-e04-800" / "checks.json"
        checks = json.loads(path.read_text())
        del checks["generator_cpu_peak_pct"]
        checks["generator_cpu_limit_pct"] = None
        for workers in ("unavailable", None, {"worker1": "unavailable", "worker2": None}):
            with self.subTest(workers=workers):
                path.write_text(json.dumps(checks | {"worker_cpu_cores": workers}))
                pool = pb24.values(records, "case", {})["rr_capacity"]["e04"]
                evidence = pool["terminal_failures"][0]
                self.assertEqual(evidence["generator_cpu_peak_pct"], "unavailable")
                self.assertIsNone(evidence["generator_cpu_limit_pct"])
                self.assertEqual(evidence["worker_cpu_cores"], workers)

    def test_knee_saturation_uses_only_the_lowest_failing_step(self):
        coarse = {"valid": False, "invalid_reason": "system entered sleep", "peak": 161,
                  "console": "dial tcp: no route to host\n"}
        boundary = {"attempts": 10890, "successes": 10890, "dropped": 110}
        records = self.campaign(terminal={
            **dict.fromkeys(pb24.attempts_for("case-knee", 1100), coarse),
            "case-knee-200": boundary,
        })
        result = pb24.values(records, "case", {})["concurrent_capacity"]
        self.assertEqual(result["knee_runs"], list(pb24.attempts_for("case-knee", 200)))
        self.assertIsNone(result["last_below_knee"]["owner_saturation_decision"])
        self.assertEqual(result["last_below_knee"]["terminal_failures"][0]["dropped"], 110)
        self.assertTrue((records.results / "case-knee-1100" / "k6.log").is_file())

        self.update_row(records, "case-knee-200", dropped=111)
        with self.assertRaisesRegex(ValueError, "case-knee: .*pending owner saturation decision"):
            pb24.values(records, "case", {})
        path = records.results / "case-knee-200-r2" / "checks.json"
        checks = json.loads(path.read_text())
        checks["generator_cpu_peak_pct"] = 161
        path.write_text(json.dumps(checks))
        with self.assertRaisesRegex(ValueError, "case-knee: .*generator limited"):
            pb24.values(records, "case", {"case-knee": "saturated"})

    def test_knee_refuses_terminal_non_load_reasons_even_without_latency(self):
        sleep = "system entered sleep at 2026-11-30T09:40:23Z"
        mixed = "k6 exit code 99; generator CPU sample gap 12s exceeds 10s"
        unknown = "dropped share exceeds 1% (250 dropped, 10500 attempts) extra text"
        reasons = dict(zip(("knee-200", "knee-200-r2", "knee-200-r3"), (sleep, mixed, unknown)))
        records = self.lab(lambda name, env: {"valid": False, "invalid_reason": reasons[name]} if name in reasons
                           else {"class_latency": latencies(10 if env["RATE"] == "100" else 21)})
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
                                   if int(env["RATE"]) > 100 else {})
                with contextlib.redirect_stdout(io.StringIO()), self.assertRaisesRegex(
                        ValueError, "rerun under a new name"):
                    pb24.climb(records, f"{label}-case", mix, target, weak, vus, pb24.CONFIG)
                self.assertTrue((records.results / f"{label}-case-200" / "checks.json").is_file())
                self.assertTrue((records.results / f"{label}-case-climb.log").read_text().endswith(
                    "sustainable_rate=unavailable\n"))

    def test_values_accepts_runs_appended_after_campaign_outputs(self):
        records = self.campaign()
        init_identity_repo(records.root)
        row = dict.fromkeys(HEADER, "not_applicable")
        row.update(run_id="appended-after-campaign", git_commit="abc", run_valid="false")
        with (records.results / "runs.csv").open("a", newline="") as stream:
            csv.DictWriter(stream, fieldnames=HEADER).writerow(row)
        (records.results / "appended-after-campaign").mkdir()

        values = pb24.values(records, "case", {})

        self.assertEqual(values["lrt"]["factor"], 0.2)

    def test_values_can_use_a_single_renamed_climb(self):
        records = self.campaign()
        init_identity_repo(records.root)
        with contextlib.redirect_stdout(io.StringIO()):
            records.outcome = lambda _, env: {
                "successes": 9000 if int(env["RATE"]) > 100 else 10500, "worker1_cores": 0.475,
            }
            pb24.climb(records, "retry-worker-weak", "e04", "worker1", "a", 200, pb24.CONFIG)
        output = io.StringIO()
        with patch.object(pb24, "ROOT", records.root), patch("sys.argv", [
            "pb24.py", "values", "--prefix", "case", "--climb-prefix", "worker-weak=retry",
        ]), contextlib.redirect_stdout(output):
            self.assertEqual(pb24.main(), 0)
        values = json.loads(output.getvalue())
        self.assertEqual(values["e05"]["weak"]["rate_rps"], 100)
        self.assertEqual(values["e05"]["weak"]["runs"], ["retry-worker-weak-100"])
        self.assertEqual(values["rr_capacity"]["e04"]["runs"], ["case-pool-e04-700"])

    def test_values_rejects_retry_with_different_run_settings(self):
        records = self.campaign()
        records.outcome = lambda _, env: {
            "successes": 9000 if int(env["RATE"]) > 100 else 10500, "worker1_cores": 0.475,
        }
        with contextlib.redirect_stdout(io.StringIO()):
            pb24.climb(records, "retry-worker-weak", "e04", "worker1", "a", 200, pb24.CONFIG)
        names = pb24.climb_names("case", ["worker-weak=retry"])
        name = "retry-worker-weak-100"
        file = records.results / name / "env.json"
        original = file.read_text()
        for field, value in (("mix", "io"), ("vus", "50"), ("weak", "none"),
                             ("proxy_config", "config/proxy.compose.json"), ("worker_config", "config/other.json"),
                             ("git_commit", "different")):
            with self.subTest(field=field):
                env = json.loads(original)
                if field == "git_commit":
                    env[field] = value
                    self.update_row(records, name, git_commit=value)
                    diagnostic = "git_commit different differs"
                else:
                    env["load"][field] = value
                    diagnostic = "recorded load differs"
                file.write_text(json.dumps(env))
                with self.assertRaisesRegex(ValueError, f"{name}: {diagnostic}"):
                    pb24.values(records, "case", {}, names=names)

    def test_values_rejects_retry_with_different_idle_run(self):
        records = self.campaign()
        _, env = next(pb24.fixed_stage("idle", "other"))
        records.write("other-idle", env, class_latency=latencies(10.4))
        records.outcome = lambda _, env: {"class_latency": latencies(20 if env["RATE"] == "100" else 21, mean=11)}
        with (patch.object(pb24, "ROOT", records.root), patch.object(pb24, "Records", return_value=records),
              patch.object(pb24, "clean_commit", return_value="abc"), contextlib.redirect_stdout(io.StringIO())):
            with patch("sys.argv", [
                "pb24.py", "climb", "retry-knee", "--mix", "e04", "--target", "worker1", "--weak", "none",
                "--vus", "200", "--proxy-config", pb24.CONFIG, "--idle-run", "other-idle",
            ]):
                self.assertEqual(pb24.main(), 0)
                self.assertIn("idle_run=other-idle\n", (records.results / "retry-knee-climb.log").read_text())
            with patch("sys.argv", ["pb24.py", "values", "--prefix", "case", "--climb-prefix", "knee=retry"]):
                output = io.StringIO()
                with contextlib.redirect_stdout(output):
                    try:
                        pb24.main()
                    except SystemExit as error:
                        self.assertEqual(error.code, 1)
                    else:
                        result = json.loads(output.getvalue())["concurrent_capacity"]
                        self.fail(f"knee measured against other-idle (10.4 ms) was attributed to {result['idle_run']} "
                                  f"({result['idle_p95_ms']['cpu']} ms), output {result['units']} capacity units")
            with patch("sys.argv", [
                "pb24.py", "values", "--prefix", "case", "--climb-prefix", "knee=retry", "--stage-prefix", "idle=other",
            ]), contextlib.redirect_stdout(io.StringIO()) as output:
                self.assertEqual(pb24.main(), 0)
                self.assertEqual(json.loads(output.getvalue())["concurrent_capacity"]["idle_run"], "other-idle")

    def test_run_and_values_select_individual_fixed_stage_reruns(self):
        records = self.campaign()
        records.outcome = lambda _, env: {"class_latency": latencies(8, count=10500), "p95": 3}
        with (patch.object(pb24, "Records", return_value=records),
              patch.object(pb24, "clean_commit", return_value="abc"), contextlib.redirect_stdout(io.StringIO())):
            for stage in pb24.FIXED_STAGES:
                with patch("sys.argv", ["pb24.py", "run", stage, "--prefix", "case", "--stage-prefix", f"{stage}=retry"]):
                    self.assertEqual(pb24.main(), 0)
            with patch("sys.argv", [
                "pb24.py", "run", "knee", "--prefix", "case", "--stage-prefix", "idle=retry", "--dry-run",
            ]), contextlib.redirect_stdout(io.StringIO()) as output:
                self.assertEqual(pb24.main(), 0)
                self.assertIn("--idle-run retry-idle", output.getvalue())
            with patch("sys.argv", [
                "pb24.py", "values", "--prefix", "case", "--stage-prefix", "reference=retry",
                "--stage-prefix", "lrt=retry",
            ]), contextlib.redirect_stdout(io.StringIO()) as output:
                self.assertEqual(pb24.main(), 0)
                values = json.loads(output.getvalue())
        self.assertEqual(values["concurrent_capacity"]["idle_run"], "case-idle")
        self.assertEqual(values["reference_latency"]["cpu"]["run"], "retry-reference-cpu")
        self.assertEqual(values["lrt"]["factors"]["0.2"]["runs"], [f"retry-lrt-a2-s{i}" for i in range(1, 6)])
        self.assertEqual(values["rr_capacity"]["e04"]["runs"], ["case-pool-e04-700"])
        sweep = [env for name, env in records.calls if name.startswith("retry-lrt-")]
        self.assertEqual(len(sweep), 15)
        self.assertTrue(all((env["RATE"], env["VUS"]) == ("175", "200") for env in sweep))
        self.assertTrue(all(env["VUS"] == "50" for name, env in records.calls
                            if name.startswith(("retry-idle", "retry-reference-"))))

    def test_values_rejects_previous_lrt_sweep_parameters(self):
        records = self.campaign()
        name = "case-lrt-a2-s1"
        path = records.results / name / "env.json"
        original = json.loads(path.read_text())
        for vus, rate in (("50", "175"), ("200", "350")):
            with self.subTest(vus=vus, rate=rate):
                path.write_text(json.dumps(original | {"load": original["load"] | {"vus": vus, "rate_per_s": rate}}))
                self.update_row(records, name, offered_rps=rate)
                with self.assertRaisesRegex(ValueError, f"{name}: recorded load differs"):
                    pb24.values(records, "case", {})

    def test_lrt_requires_every_run_of_the_amended_sweep(self):
        records = self.campaign(pool_e04=4000)
        for prefix, rate, vus in (("pb24", 2000, "50"), ("pb24v200", 2000, "200")):
            name, env = next(pb24.fixed_stage("lrt", prefix, rate))
            records.write(name, env | {"VUS": vus}, valid=False)
        result = pb24.values(records, "case", {})["lrt"]
        self.assertEqual(result["offered_rps"], 1000)
        self.assertEqual(
            {factor: evidence["runs"] for factor, evidence in result["factors"].items()},
            {factor: [f"case-lrt-a{factor[-1]}-s{seed}" for seed in range(1, 6)]
             for factor in ("0.1", "0.2", "0.5")},
        )
        missing = "case-lrt-a5-s5"
        path = records.results / "runs.csv"
        path.write_text("".join(line for line in path.read_text().splitlines(keepends=True)
                                if not line.startswith(f"{missing},")))
        with self.assertRaisesRegex(ValueError, f"{missing}: expected one CSV row, found 0"):
            pb24.values(records, "case", {})
        for prefix in ("pb24", "pb24v200"):
            with self.subTest(prefix=prefix), self.assertRaises(ValueError):
                pb24.values(records, "case", {}, stage_prefixes={"lrt": prefix})

    def test_lrt_sweep_rate_and_evidence_follow_selected_pool_climb(self):
        records = self.campaign(pool_e04=4000)
        records.outcome = lambda _, env: {"successes": 9000} if int(env["RATE"]) > 8000 else {}
        with contextlib.redirect_stdout(io.StringIO()):
            pb24.climb(records, "larger-pool-e04", "e04", "pool", "none", 50, pb24.CONFIG)
        for name, env in pb24.fixed_stage("lrt", "larger", 2000):
            records.write(name, env, attempts=120000, successes=120000, class_latency=latencies(8, count=40000))

        names = pb24.climb_names("case", ["pool-e04=larger"])
        result = pb24.values(records, "case", {}, names=names, stage_prefixes={"lrt": "larger"})
        self.assertEqual(result["rr_capacity"]["e04"]["rate_rps"], 8000)
        self.assertEqual(result["lrt"]["offered_rps"], 2000)
        self.assertEqual(result["lrt"]["pool_capacity_runs"], ["larger-pool-e04-8000"])
        with self.assertRaisesRegex(ValueError, r"case-lrt-.*: recorded load differs"):
            pb24.values(records, "case", {}, names=names)

    def test_values_rejects_changed_config_content_at_same_paths(self):
        name = "case-reference-cpu"
        for changed in ("proxy", "worker", "same-run-csv-mismatch", "duplicate-run-id"):
            with self.subTest(config=changed):
                records = self.campaign()
                file = records.results / name / "env.json"
                env = json.loads(file.read_text())
                proxy, worker = records.config(pb24.CONFIG), records.config("config/worker.json")
                if changed in ("proxy", "same-run-csv-mismatch"):
                    proxy["lrt_ewma_alpha"] = 0.5
                else:
                    worker["light_bytes"] = 2048
                config_hash = config_digest(proxy, worker)
                if changed == "duplicate-run-id":
                    path = records.results / "runs.csv"
                    with path.open(newline="") as stream:
                        row = next(row for row in csv.DictReader(stream) if row["run_id"] == name)
                    with path.open("a", newline="") as stream:
                        csv.DictWriter(stream, HEADER).writerow(dict(row, config_hash=config_hash))
                    with self.assertRaisesRegex(ValueError, f"{name}: expected one CSV row, found 2"):
                        pb24.values(records, "case", {})
                    continue
                if changed != "same-run-csv-mismatch":
                    env["config_hash"] = config_hash
                    file.write_text(json.dumps(env))
                self.update_row(records, name, config_hash=config_hash)
                try:
                    values = pb24.values(records, "case", {})
                except ValueError as error:
                    self.assertRegex(str(error), "config|hash")
                else:
                    self.fail(f"same config paths and commit abc with altered {changed} content still produced "
                              f"{values['reference_latency']['cpu']}")

    def test_values_checks_current_config_with_runrecord_identity(self):
        records = self.campaign()
        init_identity_repo(records.root)
        reader = pb24.Records(records.root)
        self.assertEqual(pb24.values(reader, "case", {})["lrt"]["factor"], 0.2)
        # All recorded hashes still agree for these paths, but the current file changed.
        (reader.root / pb24.CONFIG).write_text('{"lrt_ewma_alpha": 0.5}')
        with self.assertRaisesRegex(ValueError, r"case-idle: recorded config_hash differs from current config"):
            pb24.values(reader, "case", {})

    def test_values_refuses_host_errors_in_the_terminal_step(self):
        records = self.campaign(terminal={
            "case-pool-light-700-r2": {"successes": 10500},
            "pool-e04": {"valid": False, "invalid_reason": "k6 exit code 99"},
        })
        for name, phrase in (("case-pool-light-700-r2", "No route to host"),
                             ("case-pool-e04-800-r3", "no such host")):
            (records.results / name / "k6.log").write_text(f"measure_start\nRequest Failed\ndial tcp: {phrase}\n")
        with self.assertRaises(ValueError) as refused:
            pb24.values(records, "case", {})
        self.assertIn("case-pool-light-700-r2: host network error (No route to host)", str(refused.exception))
        self.assertIn("case-pool-e04-800-r3: host network error (no such host)", str(refused.exception))

    def test_fixed_stages_refuse_low_success_share(self):
        for stage in ("idle", "reference", "lrt"):
            with self.subTest(stage=stage):
                records = self.lab(lambda *_: {"attempts": 11000, "successes": 10889,
                                               "class_latency": latencies(8, count=10889)})
                with (patch.object(pb24, "clean_commit", return_value="abc"),
                      patch.object(pb24, "pool_e04", return_value=200),
                      self.assertRaisesRegex(ValueError, "need at least 99% success")):
                    pb24.run_stage(records, stage, "case", {}, False)
                self.assertEqual(len(records.calls), 1)
                name, _ = records.calls[0]
                self.update_row(records, name, successes=10890)
                records.read(name).require_successes(stage)

    def test_values_enforces_sample_and_class_evidence(self):
        for name, successes, class_data, diagnostic in (
            ("case-idle", 9999, latencies(10), "at least 10000 successes"),
            ("case-idle", 10500, {"light": {"p95_ms": 10}}, "missing cpu p95_ms"),
            ("case-reference-cpu", 10500, latencies(8, count=9999), "fewer than 10000 class successes"),
            ("case-lrt-a1-s1", 9999, latencies(8), "at least 10000 successes"),
            ("case-lrt-a1-s1", 10800, {"light": {"count": 8400}, "cpu": {"count": 2400}}, "missing io"),
            ("case-lrt-a1-s1", 10800, latencies(8), "at least 99% success"),
            ("case-lrt-a1-s1", 12000, latencies(8) | {"io": {"count": 0}}, "no successful io requests"),
        ):
            with self.subTest(name=name, successes=successes, diagnostic=diagnostic):
                records = self.campaign()
                file = records.results / name / "checks.json"
                checks = json.loads(file.read_text())
                checks["class_latency"] = class_data
                file.write_text(json.dumps(checks))
                self.update_row(records, name, attempts=12000 if name.startswith("case-lrt") else 10500,
                                successes=successes)
                with self.assertRaisesRegex(ValueError, diagnostic):
                    pb24.values(records, "case", {})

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
        self.assertEqual(text.count("experiments/climb.sh"), 5)
        self.assertEqual(text.count("POLICY=lrt"), 15)
        self.assertEqual(text.count("RATE=20 DURATION=530s"), 4)
        self.assertNotIn("cost-", text)
        self.assertTrue(all("VUS=200" in line for line in text.splitlines() if "POLICY=lrt" in line))
        self.assertIn("--idle-run case-idle", text)
        self.assertFalse(records.calls)
        name, env = next(pb24.fixed_stage("reference", "case"))
        records.write(name, env)
        with patch.object(pb24, "clean_commit", return_value="abc"), self.assertRaises(FileExistsError):
            pb24.run_stage(records, "reference", "case", {}, dry_run=False)
        self.assertFalse(records.calls)

    def amend_stage(self, records, stage, *, dry_run=False, prefix="amend", commit="abc"):
        output = io.StringIO()
        with patch.object(pb24, "clean_commit", return_value=commit), contextlib.redirect_stdout(output):
            pb24.run_stage(records, stage, prefix, {}, dry_run=dry_run)
        return output.getvalue()

    def amend_report(self, records):
        reader = pb24.Records(records.root)
        output = io.StringIO()
        with (patch.object(pb24, "Records", return_value=reader),
              patch.object(reader, "current_config_hash", side_effect=records.current_config_hash),
              patch.object(sys, "argv", ["pb24.py", "amend-values", "--prefix", "amend"]),
              contextlib.redirect_stdout(output)):
            self.assertEqual(pb24.main(), 0)
        return json.loads(output.getvalue())

    def second_capacity_report(self, records, *, refused=False):
        reader = pb24.Records(records.root)
        output, error = io.StringIO(), io.StringIO()
        with (patch.object(pb24, "Records", return_value=reader),
              patch.object(reader, "current_config_hash", side_effect=records.current_config_hash),
              patch.object(sys, "argv", ["pb24.py", "amend-values", "--prefix", "amend", "--second-attempt"]),
              contextlib.redirect_stdout(output), contextlib.redirect_stderr(error)):
            if refused:
                with self.assertRaises(SystemExit) as stopped:
                    pb24.main()
                self.assertEqual(stopped.exception.code, 1)
            else:
                self.assertEqual(pb24.main(), 0)
        capacity = json.loads(output.getvalue())["capacity"]
        if refused:
            self.assertIn(capacity["reason"], error.getvalue())
        return capacity

    def second_capacity_lab(self, *, knee=1200, slow=(), io_means=(2,) * 5, bad_run=None):
        def outcome(name, env):
            rate = int(env["RATE"])
            if rate == 20:
                return {"class_latency": latencies(10)}
            attempt = int(name[-1]) if name[-3:-1] == "-r" else 1
            if rate >= knee:
                stats = latencies(10)
                stats["cpu"]["p95_ms"] = 21
                return {"class_latency": stats}
            stats = latencies(35, count=7000, mean=3)
            stats["cpu"].update(count=2000, p95_ms=21 if attempt in slow else 20, mean_ms=4.5)
            stats["io"].update(count=1500, mean_ms=io_means[attempt - 1])
            return {"class_latency": stats} | (bad_run if attempt == 5 and bad_run else {})

        return self.lab(outcome)

    def test_second_capacity_accepts_one_outlier_at_exact_twenty_percent_and_rounds_both_medians_half_up(self):
        records = self.second_capacity_lab(slow=(2,), io_means=(1, 2, 2, 22, 100))
        self.amend_stage(records, "amend-capacity-second")
        capacity = self.second_capacity_report(records)
        self.assertEqual(capacity["status"], "accepted")
        self.assertEqual(capacity["per_run_units"], [2.475, 2.5, 2.5, 3.0, 4.95])
        self.assertEqual((capacity["units"], capacity["ignore_class_units"]), (3, 6))
        self.assertEqual(capacity["runs"], ["amend-knee-f-1100", "amend-knee-f-1100-r2", "amend-knee-f-1100-r3",
                                           "amend-knee-f-1100-r4", "amend-knee-f-1100-r5"])
        self.assertEqual((capacity["idle_run"], capacity["cpu_limit_ms"]), ("amend-idle-f", 20))
        self.assertEqual(capacity["knee_runs"], ["amend-knee-f-1200", "amend-knee-f-1200-r2", "amend-knee-f-1200-r3"])
        self.assertTrue(capacity["second_attempt_after_first_result"])
        self.assertEqual(capacity["first_attempt"], {"status": "no accepted value", "evidence": "EV-217",
                                                    "per_run_units_approx": [25.19, 23.82, 38.50]})

    def test_second_capacity_retains_all_three_climb_attempts_and_accepts_one_over_cpu_limit(self):
        records = self.second_capacity_lab(slow=(1,))
        self.amend_stage(records, "amend-capacity-second")
        self.assertEqual([name for name, env in records.calls if env["RATE"] == "1100"], [
            "amend-knee-f-1100", "amend-knee-f-1100-r2", "amend-knee-f-1100-r3",
            "amend-knee-f-1100-r4", "amend-knee-f-1100-r5",
        ])
        self.assertEqual([name for name, _ in records.calls[-2:]], ["amend-knee-f-1100-r4", "amend-knee-f-1100-r5"])
        capacity = self.second_capacity_report(records)
        self.assertEqual(capacity["status"], "accepted")
        self.assertEqual(capacity["per_run_units"], [2.5] * 5)

    def test_second_capacity_rejects_two_over_cpu_limit_or_two_outliers(self):
        for settings, diagnostic in (
            ({"slow": (2, 5)}, "CPU P95"),
            ({"io_means": (1, 2, 2, 22.1, 100)}, "median"),
        ):
            with self.subTest(settings=settings):
                records = self.second_capacity_lab(**settings)
                self.amend_stage(records, "amend-capacity-second")
                capacity = self.second_capacity_report(records)
                self.assertEqual(capacity["status"], "no accepted value")
                self.assertIn(diagnostic, capacity["reason"])
                self.assertEqual(len(capacity["per_run_units"]), 5)
                self.assertIsNone(capacity["units"])
                self.assertEqual(capacity["declared_limit_units"], 7)
                self.assertFalse(capacity["declared_limit_confirmed"])

    def test_second_capacity_requires_every_run_to_meet_base_criteria(self):
        for bad_run, diagnostic in (
            ({"valid": False}, "invalid"),
            ({"successes": 9999, "attempts": 9999}, "below 10000"),
            ({"successes": 10000}, "below 99%"),
        ):
            with self.subTest(bad_run=bad_run):
                records = self.second_capacity_lab(bad_run=bad_run)
                self.amend_stage(records, "amend-capacity-second")
                capacity = self.second_capacity_report(records)
                self.assertEqual(capacity["status"], "no accepted value")
                self.assertIn(diagnostic, capacity["reason"])
                self.assertEqual(capacity["per_run_units"], [2.5, 2.5, 2.5, 2.5, None])

    def test_second_capacity_without_a_knee_collects_no_top_ups(self):
        records = self.second_capacity_lab(knee=1100)
        self.amend_stage(records, "amend-capacity-second")
        capacity = self.second_capacity_report(records)
        self.assertEqual(capacity["status"], "no knee")
        self.assertEqual(capacity["reason"], "the first step failed")
        self.assertEqual(capacity["declared_limit_units"], 7)
        self.assertEqual([env["RATE"] for _, env in records.calls], ["20", "1100", "1100", "1100"])

    def test_second_capacity_replays_an_interrupted_final_top_up_if_fully_archived(self):
        complete = self.second_capacity_lab()
        self.amend_stage(complete, "amend-capacity-second")
        records = self.second_capacity_lab()
        reader = pb24.Records(records.root)

        def launch(args, *, cwd, env):
            name = args[-1]
            records.write(name, env, **records.outcome(name, env))
            return 0, signal.SIGTERM if name == "amend-knee-f-1100-r5" else None

        with (patch.object(pb24, "wait_for_host"),
              patch.object(reader, "current_config_hash", side_effect=records.current_config_hash),
              patch.object(pb24, "wait_for_pilot", side_effect=launch),
              self.assertRaises(SystemExit) as stopped):
            self.amend_stage(reader, "amend-capacity-second")
        self.assertEqual(stopped.exception.code, 143)
        self.assertTrue((records.results / "amend-knee-f-1100-r5" / "checks.json").is_file())
        self.assertEqual(self.second_capacity_report(records), self.second_capacity_report(complete))

    def test_second_capacity_refuses_foreign_top_up_commit_config_or_load(self):
        records = self.second_capacity_lab()
        self.amend_stage(records, "amend-capacity-second")
        name = "amend-knee-f-1100-r5"
        path = records.results / name / "env.json"
        original = json.loads(path.read_text())
        for field, changed, diagnostic in (
            ("git_commit", "foreign", "git_commit"),
            ("config_hash", "foreign", "config_hash"),
            ("load", original["load"] | {"vus": "50"}, "recorded load differs"),
        ):
            with self.subTest(field=field):
                path.write_text(json.dumps(original | {field: changed}))
                if field != "load":
                    self.update_row(records, name, **{field: changed})
                capacity = self.second_capacity_report(records, refused=True)
                self.assertEqual(capacity["status"], "refused")
                self.assertIn(diagnostic, capacity["reason"])
                if field != "load":
                    self.update_row(records, name, **{field: original[field]})

    def test_second_capacity_refuses_existing_fourth_or_fifth_attempt_before_running_idle(self):
        for attempt in ("r4", "r5"):
            with self.subTest(attempt=attempt):
                records = self.second_capacity_lab()
                (records.results / f"amend-knee-f-1100-{attempt}").mkdir()
                with self.assertRaisesRegex(FileExistsError, "amend-knee-f"):
                    self.amend_stage(records, "amend-capacity-second")
                self.assertEqual(records.calls, [])

    def test_capacity_rules_cannot_read_each_others_records(self):
        first = self.amend_capacity_lab()
        self.amend_stage(first, "amend-capacity")
        absent = self.second_capacity_report(first)
        self.assertEqual(absent["status"], "not collected")
        self.assertTrue(absent["reason"])

        second = self.second_capacity_lab()
        self.amend_stage(second, "amend-capacity-second")
        with contextlib.redirect_stderr(io.StringIO()) as error, self.assertRaises(SystemExit):
            self.amend_report(second)
        self.assertIn("no amendment runs collected", error.getvalue())
        self.amend_stage(second, "amend-capacity")
        self.assertEqual(self.amend_report(second)["capacity"]["runs"],
                         ["amend-knee-1100", "amend-knee-1100-r2", "amend-knee-1100-r3"])
        self.assertEqual(self.second_capacity_report(second)["runs"][-1], "amend-knee-f-1100-r5")

    def test_second_capacity_dry_run_previews_section_f_only(self):
        records = self.second_capacity_lab()
        preview = self.amend_stage(records, "amend-capacity-second", dry_run=True)
        self.assertIn("amend-idle-f", preview)
        self.assertIn("RATE=20 DURATION=530s", preview)
        self.assertIn("amend-knee-f-1100", preview)
        self.assertIn("RATE=1100 DURATION=60s", preview)
        self.assertIn("-r5", preview)
        self.assertEqual(records.calls, [])
        self.assertEqual(list(records.results.iterdir()), [])

    def test_second_adversarial_1_retries_and_independent_medians_at_the_boundaries(self):
        # Tuple entries are the (successful count, mean ms) for light, CPU and IO.
        measurements = (
            ((6000, 3), (2000, 3.5), (2000, 2)),
            ((5000, 4.222), (2000, 4), (3890, 1)),
            ((6000, 1), (2000, 5), (2000, 2)),
            ((6000, 3), (2000, 4.5), (2000, 4)),
            ((6000, 3), (2000, 4.5), (2000, 20)),
        )
        sample_names = ["amend-knee-f-1200", *(f"amend-knee-f-1200-r{i}" for i in range(2, 6))]

        def outcome(name, env):
            rate = int(env["RATE"])
            stats = latencies(10)
            if rate == 1300:
                stats["cpu"]["p95_ms"] = 20 if name.endswith("-r2") else 21
            if rate != 1200:
                return {"class_latency": stats}
            index = sample_names.index(name)
            for cls, (count, mean) in zip(pb24.CLASSES, measurements[index]):
                stats[cls].update(count=count, mean_ms=mean)
            stats["io"]["p95_ms"] = 35
            stats["cpu"]["p95_ms"] = 21 if index == 0 else 20
            return {"class_latency": stats, "successes": 10890 if index == 1 else 10000,
                    "attempts": 11000 if index == 1 else 10101}

        records = self.lab(outcome)
        output = self.amend_stage(records, "amend-capacity-second")
        collected = json.loads(output[output.index("{"):])
        self.assertEqual([name for name, _ in records.calls], [
            "amend-idle-f", "amend-knee-f-1100", *sample_names[:3],
            "amend-knee-f-1300", "amend-knee-f-1300-r2", "amend-knee-f-1300-r3", *sample_names[3:],
        ])
        self.assertEqual(collected, self.second_capacity_report(records))
        self.assertEqual(collected["status"], "accepted")
        self.assertEqual(collected["runs"], sample_names)
        self.assertEqual(collected["knee_runs"], ["amend-knee-f-1300", "amend-knee-f-1300-r3"])
        self.assertEqual(collected["per_run_units"], [2, 137 / 60, 2.5, 152 / 60, 184 / 60])
        # Weighted work's median is r3 (2.5); equal-cost work's median is r2 (5.5).
        self.assertEqual((collected["units"], collected["ignore_class_units"]), (3, 6))

    def test_second_adversarial_1_invalid_crossings_do_not_confirm_a_knee(self):
        def outcome(name, env):
            if env["RATE"] == "1200":
                return {"class_latency": latencies(21), "valid": not name.endswith(("-r2", "-r3")),
                        "invalid_reason": "k6 exit code 99"}
            return {"class_latency": latencies(10)}

        records = self.lab(outcome)
        self.amend_stage(records, "amend-capacity-second")
        capacity = self.second_capacity_report(records)
        self.assertEqual(capacity["status"], "no knee")
        self.assertEqual(capacity["knee_runs"], ["amend-knee-f-1200"])
        self.assertIsNone(capacity["units"])
        self.assertEqual(capacity["declared_limit_units"], 7)
        self.assertEqual([env["RATE"] for _, env in records.calls], ["20", "1100", "1200", "1200", "1200"])

    def test_second_adversarial_2_and_6_same_prefix_reports_are_independent(self):
        first = self.amend_capacity_lab()
        second = self.second_capacity_lab(knee=1300)

        def outcome(name, env):
            if name.startswith("amend-pool-e04-"):
                return {"successes": 9999 if int(env["RATE"]) >= 4100 else 10500}
            if name == "amend-idle-f" or name.startswith("amend-knee-f-"):
                return second.outcome(name, env)
            return first.outcome(name, env)

        records = self.lab(outcome)
        self.amend_stage(records, "amend-capacity")
        self.amend_stage(records, "amend-pool")
        original = self.amend_report(records)
        self.assertEqual(original["capacity"]["status"], "accepted")
        self.assertEqual(original["e04_pool"]["offered_rps"], 2000)
        self.amend_stage(records, "amend-capacity-second")
        self.assertEqual(self.amend_report(records), original)
        capacity = self.second_capacity_report(records)
        self.assertEqual(capacity["status"], "accepted")
        self.assertEqual(capacity["runs"][0], "amend-knee-f-1200")
        (records.results / "amend-idle" / "env.json").write_text("{")
        self.assertEqual(self.second_capacity_report(records), capacity)

    def test_second_adversarial_3_partial_archive_refused_even_with_a_complete_climb(self):
        records = self.second_capacity_lab()
        self.amend_stage(records, "amend-capacity-second")
        self.assertEqual(self.second_capacity_report(records)["status"], "accepted")
        final_run = records.results / "amend-knee-f-1100-r5"
        for path, diagnostic in ((final_run, "env.json"), (final_run / "checks.json", "checks.json")):
            with self.subTest(path=path.name):
                backup = path.with_suffix(".bak")
                path.rename(backup)
                try:
                    capacity = self.second_capacity_report(records, refused=True)
                    self.assertEqual(capacity["status"], "refused")
                    self.assertIn(diagnostic, capacity["reason"])
                    self.assertIsNone(capacity["units"])
                finally:
                    backup.rename(path)

    def test_second_adversarial_4_same_prefix_refuses_to_collect_again(self):
        records = self.second_capacity_lab()
        self.amend_stage(records, "amend-capacity-second")
        calls = records.calls.copy()
        report = self.second_capacity_report(records)
        with self.assertRaisesRegex(FileExistsError, "refusing existing run amend-idle-f"):
            self.amend_stage(records, "amend-capacity-second")
        self.assertEqual(records.calls, calls)
        self.assertEqual(self.second_capacity_report(records), report)

    def test_second_adversarial_4_different_prefix_must_not_enable_a_third_attempt(self):
        for status, settings in (
            ("accepted", {}),
            ("no knee", {"knee": 1100}),
            ("no accepted value", {"slow": (2, 5)}),
        ):
            with self.subTest(status=status):
                records = self.second_capacity_lab(**settings)
                outcome = records.outcome
                records.outcome = lambda name, env: outcome(name, env) | {"commit": "archived"}
                self.amend_stage(records, "amend-capacity-second", commit="archived")
                self.assertEqual(self.second_capacity_report(records)["status"], status)
                calls = records.calls.copy()
                records.commit = "abc"
                with self.assertRaisesRegex(FileExistsError, rf"amend.*{status}"):
                    self.amend_stage(records, "amend-capacity-second", prefix="another")
                preview = self.amend_stage(records, "amend-capacity-second", prefix="another", dry_run=True)
                self.assertIn("another-idle-f", preview)
                self.assertEqual(records.calls, calls)

    def test_second_capacity_allows_a_fresh_prefix_after_refused_replay(self):
        records = self.second_capacity_lab()
        outcome = records.outcome
        records.outcome = lambda name, env: outcome(name, env) | {"commit": "archived"}
        self.amend_stage(records, "amend-capacity-second", commit="archived")
        (records.results / "amend-knee-f-1100-r5" / "checks.json").unlink()
        self.assertEqual(self.second_capacity_report(records, refused=True)["status"], "refused")
        records.outcome = outcome
        calls_before = len(records.calls)
        self.amend_stage(records, "amend-capacity-second", prefix="another")
        self.assertEqual(records.calls[calls_before][0], "another-idle-f")
        calls = records.calls.copy()
        with self.assertRaisesRegex(FileExistsError, "another.*accepted"):
            self.amend_stage(records, "amend-capacity-second", prefix="third")
        self.assertEqual(records.calls, calls)

    def test_second_adversarial_5_complete_records_replay_the_collection_report(self):
        records = self.second_capacity_lab(slow=(1,))
        marker = records.results / "amend-knee-f-top-up.log"
        final_run = records.results / "amend-knee-f-1100-r5"
        collected = self.amend_stage(records, "amend-capacity-second")
        self.assertEqual([name for name, _ in records.calls[-2:]],
                         ["amend-knee-f-1100-r4", "amend-knee-f-1100-r5"])
        self.assertTrue((final_run / "checks.json").is_file())
        with self.assertRaises(FileExistsError):
            self.amend_stage(records, "amend-capacity-second")
        capacity = pb24.amend_values(records, "amend", second_attempt=True)["capacity"]
        self.assertEqual(capacity["status"], "accepted", capacity.get("reason"))
        self.assertFalse(marker.exists())
        self.assertEqual(self.second_capacity_report(records), json.loads(collected[collected.index("{"):]))

    def test_second_adversarial_5_can_replay_after_transient_read_error_after_top_ups(self):
        records = self.second_capacity_lab(slow=(1,))
        final_run = "amend-knee-f-1100-r5"
        original_read = records.read

        def read(name, *args, config_hashes=None):
            if name == final_run and config_hashes is not None:
                raise OSError("injected post-collection read failure")
            return original_read(name, *args, config_hashes=config_hashes)

        with (patch.object(records, "read", side_effect=read),
              self.assertRaisesRegex(OSError, "injected post-collection read failure")):
            self.amend_stage(records, "amend-capacity-second")
        self.assertTrue((records.results / final_run / "checks.json").is_file())
        self.assertEqual(self.second_capacity_report(records)["status"], "accepted")

    def amend_capacity_lab(self, *, knee=1200, above=3, top_up=None):
        def outcome(name, env):
            rate = int(env["RATE"])
            if rate == 20:
                return {"class_latency": latencies(10)}
            if rate >= knee:
                attempt = int(name[-1]) if name.endswith(("-r2", "-r3")) else 1
                stats = latencies(10)
                stats["cpu"]["p95_ms"] = 21 if attempt <= above else 20
                return {"class_latency": stats, "successes": 9900}
            # Light and I/O exceed twice idle. Mean latency and cost differ by class.
            stats = latencies(35, count=0, mean=1)
            stats["light"]["count"] = 7000
            stats["cpu"].update(count=2000, p95_ms=20, mean_ms=5)
            stats["io"]["count"] = 1500
            result = {"class_latency": stats}
            if top_up == "retry" and name == "amend-knee-1100":
                result["successes"] = 9900
            if name.endswith("-r2"):
                if top_up == "latency":
                    stats["cpu"]["p95_ms"] = 21
                elif top_up == "outlier":
                    stats["cpu"]["mean_ms"] = 10
                elif top_up == "boundary":
                    stats["io"]["mean_ms"] = 34
            return result

        return self.lab(outcome)

    def test_amend_capacity_uses_cpu_knee_and_three_weighted_runs(self):
        records = self.amend_capacity_lab(above=2)
        self.amend_stage(records, "amend-capacity")
        self.assertEqual([(name, env["RATE"], env["VUS"]) for name, env in records.calls], [
            ("amend-idle", "20", "50"), ("amend-knee-1100", "1100", "200"),
            ("amend-knee-1200", "1200", "200"), ("amend-knee-1200-r2", "1200", "200"),
            ("amend-knee-1200-r3", "1200", "200"), ("amend-knee-1100-r2", "1100", "200"),
            ("amend-knee-1100-r3", "1100", "200"),
        ])
        report = self.amend_report(records)
        capacity = report["capacity"]
        self.assertEqual((capacity["status"], capacity["units"], capacity["ignore_class_units"]),
                         ("accepted", 2, 3))
        self.assertEqual(capacity["per_run_units"], [2.475] * 3)
        self.assertEqual(capacity["runs"], ["amend-knee-1100", "amend-knee-1100-r2", "amend-knee-1100-r3"])
        self.assertEqual((capacity["idle_run"], capacity["cpu_limit_ms"]), ("amend-idle", 20))
        self.assertEqual(capacity["knee_runs"], ["amend-knee-1200", "amend-knee-1200-r2"])
        self.assertEqual(report["e04_pool"]["status"], "not collected")
        self.assertIsNone(report["e04_pool"]["rate_rps"])

    def test_amend_capacity_has_no_knee(self):
        for knee, above, last_attempt_rate in ((1100, 3, "1100"), (1200, 1, "1200")):
            with self.subTest(knee=knee, above=above):
                records = self.amend_capacity_lab(knee=knee, above=above)
                self.amend_stage(records, "amend-capacity")
                capacity = self.amend_report(records)["capacity"]
                self.assertEqual(capacity["status"], "no knee")
                self.assertIsNone(capacity["units"])
                self.assertEqual(records.calls[-1][1]["RATE"], last_attempt_rate)

    def test_amend_capacity_rejects_failed_top_up_and_outlying_value(self):
        for case, values in (("latency", [2.475, None, 2.475]),
                             ("outlier", [2.475, 4.808333333333334, 2.475])):
            with self.subTest(case=case):
                records = self.amend_capacity_lab(top_up=case)
                self.amend_stage(records, "amend-capacity")
                capacity = self.amend_report(records)["capacity"]
                self.assertEqual(capacity["status"], "no accepted value")
                self.assertIsNone(capacity["units"])
                self.assertIsNone(capacity["ignore_class_units"])
                self.assertEqual(capacity["per_run_units"], values)
                diagnostic = "cpu p95 21 ms exceeds twice idle" if case == "latency" else "more than 20%"
                self.assertIn("amend-knee-1100-r2", capacity["reason"])
                self.assertIn(diagnostic, capacity["reason"])

    def test_amend_capacity_explains_each_failed_run(self):
        records = self.amend_capacity_lab()
        capacity_outcome = records.outcome

        def outcome(name, env):
            result = capacity_outcome(name, env)
            if name == "amend-knee-1100-r2":
                result.update(valid=False, invalid_reason="system entered sleep")
            if name == "amend-knee-1100-r3":
                result.update(successes=9900)
            return result

        records.outcome = outcome
        self.amend_stage(records, "amend-capacity")
        capacity = self.amend_report(records)["capacity"]
        self.assertEqual(capacity["status"], "no accepted value")
        self.assertIn("amend-knee-1100-r2: invalid: system entered sleep", capacity["reason"])
        self.assertIn("amend-knee-1100-r3: successes below 10000, success share below 99%", capacity["reason"])

    def test_amend_capacity_accepts_value_exactly_twenty_percent_above_mean(self):
        records = self.amend_capacity_lab(top_up="boundary")
        self.amend_stage(records, "amend-capacity")
        capacity = self.amend_report(records)["capacity"]
        self.assertEqual(capacity["per_run_units"], [2.475, 3.3, 2.475])
        self.assertEqual((capacity["status"], capacity["units"], capacity["ignore_class_units"]),
                         ("accepted", 3, 6))

    def test_amend_capacity_cannot_replace_a_failed_attempt_below_the_knee(self):
        records = self.amend_capacity_lab(top_up="retry")
        self.amend_stage(records, "amend-capacity")
        self.assertEqual([env["RATE"] for _, env in records.calls], ["20", "1100", "1100", "1100",
                                                                     "1200", "1200", "1200"])
        capacity = self.amend_report(records)["capacity"]
        self.assertEqual(capacity["status"], "no accepted value")
        self.assertEqual(capacity["per_run_units"], [None, 2.475, 2.475])

    def test_amend_pool_labels_each_failure_and_first_step_failure(self):
        for rate, worker3, peak, expected in (
            (4100, 0.95, 160, "worker capacity"), (4100, 0.94, 160, "testbed limit"),
            (4100, 0.95, 161, "testbed limit"), (4000, 0.95, 160, "no result"),
        ):
            with self.subTest(rate=rate, worker3=worker3, peak=peak):
                def outcome(name, env):
                    if int(env["RATE"]) < rate or name.endswith("-r2") and rate == 4100:
                        return {}
                    if name.endswith("-r3") and peak > 160:
                        return {"valid": False, "invalid_reason": "generator CPU peak 161% exceeds 160%", "peak": peak}
                    return {"successes": 9000}

                records = self.lab(outcome)
                self.amend_stage(records, "amend-pool")
                self.assertEqual([env["RATE"] for _, env in records.calls],
                                 ["4000", "4100", "4100", "4100"] if rate == 4100 else ["4000"] * 3)
                self.assertTrue(all(env["VUS"] == "200" and env["TARGET"] == "http://proxy:8080"
                                    for _, env in records.calls))
                for name, _ in records.calls:
                    if f"-{rate}" in name:
                        path = records.results / name / "checks.json"
                        checks = json.loads(path.read_text())
                        checks["worker_cpu_cores"] = {"worker1": 1, "worker2": 0.95,
                                                      "worker3": worker3 if name.endswith("-r3") else 0.95}
                        path.write_text(json.dumps(checks))
                report = self.amend_report(records)
                pool = report["e04_pool"]
                self.assertEqual(pool["label"], expected)
                self.assertEqual((pool["rate_rps"], pool["offered_rps"]),
                                 (4000, 2000) if rate == 4100 else (None, None))
                failed = pool["terminal_failures"]
                self.assertEqual([entry["run_id"] for entry in failed],
                                 [f"amend-pool-e04-{rate}{suffix}" for suffix in
                                  (("", "-r3") if rate == 4100 else ("", "-r2", "-r3"))])
                self.assertEqual(failed[-1]["worker_cpu_cores"]["worker3"], worker3)
                self.assertEqual(failed[-1]["generator_cpu_peak_pct"], peak)
                self.assertEqual(report["capacity"]["status"], "not collected")

    def test_amend_values_refuses_changed_commit_config_and_log_verdict(self):
        records = self.amend_capacity_lab()
        self.amend_stage(records, "amend-capacity")
        self.amend_stage(records, "amend-pool")
        name = "amend-pool-e04-4000"
        path = records.results / name / "env.json"
        original = path.read_text()
        for field, altered in (("git_commit", "foreign"), ("config_hash", "changed")):
            with self.subTest(field=field), contextlib.redirect_stderr(io.StringIO()) as error:
                path.write_text(json.dumps(dict(json.loads(original), **{field: altered})))
                self.update_row(records, name, **{field: altered})
                with self.assertRaises(SystemExit):
                    self.amend_report(records)
                self.assertIn(field, error.getvalue())
                path.write_text(original)
                self.update_row(records, name, **{field: json.loads(original)[field]})

        log = records.results / "amend-pool-e04-climb.log"
        log.write_text(log.read_text().replace("rate=4000 duration=60s FAIL", "rate=4000 duration=60s PASS", 1))
        with contextlib.redirect_stderr(io.StringIO()) as error, self.assertRaises(SystemExit):
            self.amend_report(records)
        self.assertIn("disagrees with climb verdict", error.getvalue())

    def test_amend_values_preserves_each_section_when_the_other_is_refused(self):
        for refused, preserved, diagnostic in (
            ("capacity", "e04_pool", "git_commit"),
            ("e04_pool", "capacity", "amend-pool-e04-climb.log"),
        ):
            with self.subTest(refused=refused):
                records = self.amend_capacity_lab()
                capacity_outcome = records.outcome

                def outcome(name, env):
                    if name.startswith("amend-pool-e04-"):
                        return {"successes": 9000} if int(env["RATE"]) >= 4100 else {}
                    return capacity_outcome(name, env)

                records.outcome = outcome
                self.amend_stage(records, "amend-capacity")
                self.amend_stage(records, "amend-pool")
                expected = self.amend_report(records)
                self.assertEqual(expected["capacity"]["status"], "accepted")
                self.assertEqual(expected["e04_pool"]["rate_rps"], 4000)
                if refused == "capacity":
                    idle = records.results / "amend-idle" / "env.json"
                    idle.write_text(json.dumps(json.loads(idle.read_text()) | {"git_commit": "foreign"}))
                    self.update_row(records, "amend-idle", git_commit="foreign")
                else:
                    (records.results / "amend-pool-e04-climb.log").unlink()

                reader = pb24.Records(records.root)
                output, error = io.StringIO(), io.StringIO()
                with (patch.object(pb24, "Records", return_value=reader),
                      patch.object(reader, "current_config_hash", side_effect=records.current_config_hash),
                      patch.object(sys, "argv", ["pb24.py", "amend-values", "--prefix", "amend"]),
                      contextlib.redirect_stdout(output), contextlib.redirect_stderr(error),
                      self.assertRaises(SystemExit) as stopped):
                    pb24.main()
                self.assertEqual(stopped.exception.code, 1)
                report = json.loads(output.getvalue())
                self.assertEqual(report[preserved], expected[preserved])
                self.assertEqual(report[refused]["status"], "refused")
                self.assertIn(diagnostic, report[refused]["error"])
                self.assertEqual(error.getvalue(), f"pb24: {report[refused]['error']}\n")

    def test_amend_values_refuses_missing_campaign_and_partial_collection(self):
        records = self.amend_capacity_lab()
        with contextlib.redirect_stderr(io.StringIO()) as error, self.assertRaises(SystemExit):
            self.amend_report(records)
        self.assertIn("no amendment runs collected", error.getvalue())

        self.amend_stage(records, "amend-capacity")
        (records.results / "amend-pool-e04-4000").mkdir()
        with contextlib.redirect_stderr(io.StringIO()) as error, self.assertRaises(SystemExit):
            self.amend_report(records)
        self.assertIn("amend-pool-e04-climb.log", error.getvalue())

    def test_amend_collection_refuses_existing_names_and_foreign_commit(self):
        records = self.amend_capacity_lab()
        self.amend_stage(records, "amend-capacity")
        with self.assertRaisesRegex(FileExistsError, "amend-idle"):
            self.amend_stage(records, "amend-capacity")
        self.update_row(records, "amend-idle", git_commit="other")
        with self.assertRaisesRegex(ValueError, "git_commit"):
            self.amend_stage(records, "amend-pool")
        self.assertTrue(all("-pool-e04-" not in name for name, _ in records.calls))

    def test_amend_pool_requires_fresh_prefix_after_non_load_or_host_failure(self):
        for kind in ("non-load", "host-network"):
            with self.subTest(kind=kind):
                def outcome(name, env):
                    if env["RATE"] == "4000":
                        return {}
                    if kind == "non-load":
                        return {"valid": False, "invalid_reason": "system entered sleep"}
                    return {"successes": 9000, "console": "measure_start\ndial tcp: no route to host\n"}

                records = self.lab(outcome)
                expected = "host network error" if kind == "host-network" else "system entered sleep"
                with (contextlib.redirect_stdout(io.StringIO()),
                      self.assertRaisesRegex(ValueError, f"rerun under a new name.*{expected}")):
                    self.amend_stage(records, "amend-pool")
                self.assertEqual([name for name, _ in records.calls], [
                    "amend-pool-e04-4000", "amend-pool-e04-4100",
                    "amend-pool-e04-4100-r2", "amend-pool-e04-4100-r3",
                ])
                self.assertTrue((records.results / "amend-pool-e04-climb.log").read_text().endswith(
                    "sustainable_rate=unavailable\n"))
                with self.assertRaisesRegex(FileExistsError, "amend-pool-e04"):
                    self.amend_stage(records, "amend-pool")
                with (patch.object(pb24, "clean_commit", return_value="abc"),
                      contextlib.redirect_stdout(io.StringIO()),
                      self.assertRaisesRegex(ValueError, "rerun under a new name")):
                    pb24.run_stage(records, "amend-pool", "fresh", {}, dry_run=False)
                self.assertEqual(records.calls[4][0], "fresh-pool-e04-4000")

    def test_amend_dry_run_previews_both_stages(self):
        records = self.lab(lambda *_: {})
        capacity = self.amend_stage(records, "amend-capacity", dry_run=True)
        pool = self.amend_stage(records, "amend-pool", dry_run=True)
        self.assertIn("RATE=20 DURATION=530s", capacity)
        self.assertIn("RATE=1100 DURATION=60s", capacity)
        self.assertIn("RATE=4000 DURATION=60s", pool)
        self.assertIn("VUS=200", pool)
        self.assertIn("-r2", capacity)
        self.assertEqual(records.calls, [])

    def assert_amend_report_refuses(self, records, diagnostic):
        error = io.StringIO()
        with contextlib.redirect_stderr(error):
            try:
                report = self.amend_report(records)
            except SystemExit as stopped:
                self.assertEqual(stopped.code, 1, error.getvalue())
            else:
                capacity = report["capacity"]
                self.fail(f"expected rejection ({diagnostic}), got capacity {capacity['status']} "
                          f"with units={capacity['units']} and pool {report['e04_pool']['label']}")
        self.assertRegex(error.getvalue(), diagnostic)

    def test_adversarial_1_invalid_cpu_crossings_do_not_confirm_a_knee(self):
        def outcome(name, env):
            if int(env["RATE"]) < 1200:
                return {"class_latency": latencies(10)}
            return {"class_latency": latencies(21), "valid": not name.endswith(("-r2", "-r3")),
                    "invalid_reason": "k6 exit code 99"}

        records = self.lab(outcome)
        self.amend_stage(records, "amend-capacity")
        capacity = self.amend_report(records)["capacity"]
        self.assertEqual((capacity["status"], capacity["units"], capacity["ignore_class_units"]),
                         ("no knee", None, None))
        self.assertEqual(capacity["knee_runs"], ["amend-knee-1200"])
        self.assertEqual(records.calls[-1][0], "amend-knee-1200-r3")

    def test_adversarial_1_below_mean_twenty_percent_boundary(self):
        for mean, expected in ((8, "accepted"), (7.999, "no accepted value")):
            with self.subTest(mean=mean):
                def outcome(name, env):
                    p95 = 21 if env["RATE"] == "1200" else 10
                    return {"class_latency": latencies(p95, mean=mean if name == "amend-knee-1100-r2" else 11)}

                records = self.lab(outcome)
                self.amend_stage(records, "amend-capacity")
                capacity = self.amend_report(records)["capacity"]
                self.assertEqual(capacity["status"], expected, capacity)
                self.assertEqual((capacity["units"], capacity["ignore_class_units"]),
                                 (9, 18) if expected == "accepted" else (None, None))

    def test_adversarial_2_rejects_foreign_top_up_load(self):
        records = self.amend_capacity_lab()
        self.amend_stage(records, "amend-capacity")
        name = "amend-knee-1100-r2"
        path = records.results / name / "env.json"
        original = json.loads(path.read_text())
        for field, altered in (("rate_per_s", 1200), ("vus", 50), ("target", "http://proxy:8080"),
                               ("mix", "light"), ("seed", 2), ("policy", "lrt"), ("duration", "70s")):
            with self.subTest(field=field):
                path.write_text(json.dumps(original | {"load": original["load"] | {field: altered}}))
                self.assert_amend_report_refuses(records, f"{name}: recorded load differs")
        path.write_text(json.dumps(original))
        self.update_row(records, name, offered_rps=1200)
        self.assert_amend_report_refuses(records, f"{name}: offered rate differs")

    def test_adversarial_2_rejects_conflicting_csv_seed_and_policy(self):
        records = self.amend_capacity_lab()
        self.amend_stage(records, "amend-capacity")
        self.assertEqual(self.amend_report(records)["capacity"]["status"], "accepted")
        name = "amend-knee-1100-r2"
        for field, correct, foreign in (("seed", 1, 2), ("policy", "rr", "lrt")):
            with self.subTest(field=field):
                self.update_row(records, name, **{field: foreign})
                try:
                    self.assert_amend_report_refuses(records, f"{name}: .*{field}|{name}: run record disagrees")
                finally:
                    self.update_row(records, name, **{field: correct})

    def test_adversarial_2_rejects_reordered_truncated_duplicated_and_edited_logs(self):
        records = self.amend_capacity_lab()
        self.amend_stage(records, "amend-capacity")
        log = records.results / "amend-knee-climb.log"
        header, idle, passing, first, second, third, footer = log.read_text().splitlines()
        original = self.amend_report(records)
        self.assertEqual(original["capacity"]["status"], "accepted")
        for case, tail, diagnostic in (
            ("reordered", [second, first, third, footer], "out-of-order attempt"),
            ("truncated", [first, second, footer], "incomplete climb"),
            ("duplicated attempt", [first, second, third, third, footer], "out-of-order attempt"),
            ("duplicated footer", [first, second, third, footer, footer], None),
            ("edited reason", [first.split(" FAIL ")[0] + " FAIL criteria met", second, third, footer], None),
        ):
            with self.subTest(case=case):
                log.write_text("\n".join([header, idle, passing, *tail]) + "\n")
                if diagnostic is None:
                    # The complete run records determine the report after either log edit.
                    self.assertEqual(self.amend_report(records), original)
                else:
                    self.assert_amend_report_refuses(records, diagnostic)

    def test_adversarial_3_interrupted_collection_refuses_replay_and_preserves_archives(self):
        for interrupted, diagnostic in (
            ("amend-knee-1200-r3", "incomplete or malformed climb log"),
            ("amend-knee-1100-r2", "amend-knee-1100-r3: expected one CSV row, found 0"),
            ("amend-knee-1100-r3", None),
        ):
            with self.subTest(interrupted=interrupted):
                lab = self.amend_capacity_lab()
                records = pb24.Records(lab.root)

                def launch(args, *, cwd, env):
                    self.assertEqual(cwd, lab.root)
                    name = args[-1]
                    # A signal can reach the driver after the pilot has finished archiving.
                    lab.write(name, env, **lab.outcome(name, env))
                    return 0, signal.SIGTERM if name == interrupted else None

                def archive():
                    return {path.relative_to(lab.results): path.read_bytes()
                            for path in lab.results.rglob("*") if path.is_file()}

                with (patch.object(pb24, "wait_for_host"),
                      patch.object(records, "current_config_hash", side_effect=lab.current_config_hash),
                      patch.object(pb24, "wait_for_pilot", side_effect=launch) as pilot):
                    with self.assertRaises(SystemExit) as stopped:
                        self.amend_stage(records, "amend-capacity")
                    self.assertEqual(stopped.exception.code, 143)
                    names = [call.args[0][-1] for call in pilot.call_args_list]
                    self.assertEqual(names[-1], interrupted)
                    self.assertEqual(len(names), len(set(names)))
                    original = archive()
                    self.assertIn(Path(interrupted) / "checks.json", original)
                    with self.assertRaisesRegex(FileExistsError, "amend-idle"):
                        self.amend_stage(pb24.Records(lab.root), "amend-capacity")
                    self.assertEqual(pilot.call_count, len(names))
                    self.assertEqual(archive(), original)
                    if diagnostic is None:
                        uninterrupted = self.amend_capacity_lab()
                        self.amend_stage(uninterrupted, "amend-capacity")
                        # The final top-up was fully saved, so the run records determine the same report.
                        self.assertEqual(self.amend_report(lab), self.amend_report(uninterrupted))
                    else:
                        self.assert_amend_report_refuses(lab, diagnostic)

    def test_adversarial_4_light_and_io_spikes_cannot_move_the_cpu_knee(self):
        def outcome(_, env):
            rate = int(env["RATE"])
            stats = latencies(100 if rate == 1200 else 10)
            stats["cpu"]["p95_ms"] = 21 if rate == 1300 else 20 if rate == 1200 else 10
            return {"class_latency": stats}

        records = self.lab(outcome)
        self.amend_stage(records, "amend-capacity")
        capacity = self.amend_report(records)["capacity"]
        self.assertEqual(capacity["status"], "accepted")
        self.assertEqual(capacity["runs"], [f"amend-knee-1200{s}" for s in ("", "-r2", "-r3")])
        self.assertEqual(capacity["knee_runs"], [f"amend-knee-1300{s}" for s in ("", "-r2", "-r3")])

    def test_adversarial_5_pool_cpu_requires_numeric_evidence_in_each_failure(self):
        records = self.lab(lambda _, env: {"successes": 9000} if env["RATE"] == "4100" else {})
        self.amend_stage(records, "amend-pool")
        terminal = [records.results / f"amend-pool-e04-4100{s}" / "checks.json" for s in ("", "-r2", "-r3")]
        for path in terminal:
            checks = json.loads(path.read_text())
            checks["worker_cpu_cores"] = dict.fromkeys(("worker1", "worker2", "worker3"), 0.95)
            path.write_text(json.dumps(checks))
        self.assertEqual(self.amend_report(records)["e04_pool"]["label"], "worker capacity")
        for path, worker in zip(terminal, ("worker1", "worker2", "worker3")):
            original = json.loads(path.read_text())
            for value in (None, "0.95", True):
                with self.subTest(attempt=path.parent.name, worker=worker, value=value):
                    checks = json.loads(path.read_text())
                    if value is None:
                        del checks["worker_cpu_cores"][worker]
                    else:
                        checks["worker_cpu_cores"][worker] = value
                    path.write_text(json.dumps(checks))
                    if value is None:
                        self.assertEqual(self.amend_report(records)["e04_pool"]["label"], "testbed limit")
                    else:
                        self.assert_amend_report_refuses(records, "malformed CPU telemetry")
                    path.write_text(json.dumps(original))

    def test_adversarial_5_pool_cannot_label_a_generator_overload_as_worker_capacity(self):
        def outcome(name, env):
            if env["RATE"] == "4000":
                return {}
            if name.endswith("-r3"):
                return {"valid": False, "invalid_reason": "generator CPU peak 161% exceeds 160%", "peak": 161}
            return {"successes": 9000}

        records = self.lab(outcome)
        self.amend_stage(records, "amend-pool")
        for suffix in ("", "-r2", "-r3"):
            path = records.results / f"amend-pool-e04-4100{suffix}" / "checks.json"
            checks = json.loads(path.read_text())
            checks["worker_cpu_cores"] = dict.fromkeys(("worker1", "worker2", "worker3"), 0.95)
            path.write_text(json.dumps(checks))
        self.assertEqual(self.amend_report(records)["e04_pool"]["label"], "testbed limit")
        # The CSV still records generator overload after this single-field edit.
        checks["generator_cpu_limit_pct"] = 161
        path.write_text(json.dumps(checks))
        error = io.StringIO()
        with contextlib.redirect_stderr(error):
            try:
                pool = self.amend_report(records)["e04_pool"]
            except SystemExit as stopped:
                self.assertEqual(stopped.code, 1, error.getvalue())
            else:
                self.assertEqual(pool["label"], "testbed limit", pool["terminal_failures"][-1])

    def test_adversarial_6_legacy_cli_values_and_previews(self):
        records = self.campaign()
        for args, snippets in (
            (["values", "--prefix", "case"], ()),
            (["run", "all", "--dry-run", "--prefix", "legacy"],
             ("experiments/climb.sh legacy-pool-e04 pb24", "--vus 50", "--idle-run legacy-idle")),
            (["climb", "legacy", "--dry-run", "--mix", "e04", "--target", "worker1", "--weak", "none",
              "--vus", "200", "--proxy-config", pb24.CONFIG, "--idle-p95", "5", "10", "5"],
             ("Start at 100 requests/s and add 1000", "legacy-<rate>[-r2|-r3]")),
        ):
            with self.subTest(command=args[0]):
                output = io.StringIO()
                with (patch.object(pb24, "Records", return_value=records),
                      patch.object(sys, "argv", ["pb24.py", *args]), contextlib.redirect_stdout(output)):
                    self.assertEqual(pb24.main(), 0)
                text = output.getvalue()
                if args[0] == "values":
                    report = json.loads(text)
                    self.assertEqual(report["rr_capacity"]["e04"]["rate_rps"], 700)
                    self.assertEqual(report["concurrent_capacity"]["runs"], ["case-knee-100-r2", "case-knee-100-r3"])
                    self.assertEqual(report["lrt"]["offered_rps"], 175)
                for snippet in snippets:
                    self.assertIn(snippet, text)
        self.assertTrue(all(name.startswith("case-") for name, _ in records.calls))


if __name__ == "__main__":
    unittest.main()
