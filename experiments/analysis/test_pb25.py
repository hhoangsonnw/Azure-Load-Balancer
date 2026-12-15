from collections import Counter
import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import pb25
from test_pb24 import HEADER, LOAD_KEYS, init_identity_repo

# Stands in for experiments/pilot.sh: writes results where pilot.sh writes them for results/raw.
FAKE_PILOT = """
import csv, json, os, subprocess, sys
from pathlib import Path
name, env = sys.argv[1], os.environ
with open("calls.jsonl", "a") as log:
    log.write(json.dumps([name, dict(env)]) + "\\n")
if status := int(env.get("FAKE_EXIT", "0")):
    sys.exit(status)
valid = env.get("FAKE_INVALID", "none") not in name
commit = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
folder = Path(env["RESULTS"]) / name
folder.mkdir(parents=True)
load = {key: int(env[var]) if var in ("RATE", "VUS", "SEED", "MIN_SUCCESS") else env[var]
        for var, key in json.loads(env["FAKE_LOAD_KEYS"]).items()}
(folder / "env.json").write_text(json.dumps(
    {"name": name, "git_commit": commit, "config_hash": "hash", "scenario": env["SCENARIO"], "load": load,
     "docker": json.loads(env.get("FAKE_DOCKER_" + name, env.get("FAKE_DOCKER", '{"ncpu": 8, "mem_total_bytes": 8322383872}')))}))
(folder / "checks.json").write_text(json.dumps({"run_valid": valid}))
header = env["FAKE_HEADER"].split()
row = dict.fromkeys(header, "not_applicable")
row.update(run_id=name, scenario=env["SCENARIO"], seed=env["SEED"], policy=env["POLICY"], offered_rps=env["RATE"],
           run_valid=str(valid).lower(), git_commit=commit, config_hash="hash")
if not valid:
    row["invalid_reason"] = "k6 exit code 99"
path = Path("results/runs.csv")
new = not path.exists()
with path.open("a", newline="") as stream:
    writer = csv.DictWriter(stream, header)
    if new:
        writer.writeheader()
    writer.writerow(row)
sys.exit(0 if valid else 1)
"""


class PB25Tests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        base = Path(temporary.name)
        self.root = base / "repo"
        self.root.mkdir()
        init_identity_repo(self.root)
        pilot = base / "pilot.py"
        pilot.write_text(FAKE_PILOT)
        self.docker = base / "docker"
        self.fake_docker(pb25.DOCKER)
        probe = [sys.executable, "-c", 'print(\'{"ac_power": true, "load1": 0}\')']
        environment = patch.dict(os.environ, {
            pb25.FAKES: "1",  # the only way to run the fake pilot and host probe through the driver
            "PILOT_COMMAND": shlex.join([sys.executable, str(pilot)]), "HOST_PROBE": shlex.join(probe),
            "PATH": f"{base}{os.pathsep}{os.environ['PATH']}",
            "FAKE_LOAD_KEYS": json.dumps(LOAD_KEYS), "FAKE_HEADER": " ".join(HEADER),
        })
        environment.start()
        self.addCleanup(environment.stop)

    def fake_docker(self, output):
        self.docker.write_text(f"#!/bin/sh\necho '{output}'\n")
        self.docker.chmod(0o755)

    def run_block(self, *extra):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            status = pb25.main(["run", "demo", "--block", "4", *extra], root=self.root)
        return status, stderr.getvalue()

    def calls(self):
        log = self.root / "calls.jsonl"
        return [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []

    def test_plan_counts_order_and_fixed_values(self):
        runs = pb25.plan("demo")
        envs = [env for _, env in runs]
        self.assertEqual(len(runs), 98)
        self.assertEqual(len({name for name, _ in runs}), 98)
        self.assertEqual(Counter(env["SCENARIO"] for env in envs), {"E01": 35, "E02": 63})
        self.assertEqual(Counter(env["RATE"] for env in envs), {"3100": 21, "6200": 35, "9300": 21, "12400": 21})
        self.assertEqual(Counter(env["POLICY"] for env in envs), dict.fromkeys(pb25.POLICIES, 14))
        self.assertEqual(Counter(env["SEED"] for env in envs), {"1": 28, "2": 28, "3": 28, "4": 7, "5": 7})
        steps = list(dict.fromkeys((int(env["SEED"]), int(env["RATE"])) for env in envs))
        self.assertEqual(steps, [(block, rate) for block in (1, 2, 3) for rate in (3100, 6200, 9300, 12400)]
                         + [(4, 6200), (5, 6200)])
        for name, env in runs:
            scenario = "E01" if env["RATE"] == "6200" else "E02"
            self.assertEqual(env["SCENARIO"], scenario)
            self.assertEqual(name, f"demo-{scenario.lower()}-{env['RATE']}-{env['POLICY']}-b{env['SEED']}")
            self.assertRegex(name, r"^[a-z0-9][a-z0-9-]*$")
            config = "proxy-lrt-decay.json" if env["POLICY"] == "lrt-decay" else "proxy.json"
            self.assertEqual(env["PROXY_CONFIG"], f"config/frozen/{config}")
            self.assertTrue((pb25.ROOT / env["PROXY_CONFIG"]).is_file())
            self.assertEqual(
                [env[key] for key in ("MIX", "TARGET", "WEAK", "VUS", "WARMUP", "DURATION", "RESULTS",
                                      "MIN_SUCCESS", "FAULTS", "WORKER_CONFIG")],
                ["light", "http://proxy:8080", "none", "200", "30s", "60s", "results/raw", "10000", "",
                 "config/worker.json"])
        self.assertEqual(runs, pb25.plan("demo"))
        self.assertEqual(pb25.plan("demo", [5, 2, 2]), [run for run in runs if run[1]["SEED"] in ("2", "5")])
        # Pins the fixed seed: a different shuffle is a different experiment.
        self.assertEqual([env["POLICY"] for env in envs[:7]], ["lrt", "rr", "lr", "p2c", "wrr", "lrt-decay", "halb"])
        self.assertGreater(len({tuple(env["POLICY"] for env in envs[i:i + 7]) for i in range(0, 98, 7)}), 10)

    def test_repeated_block_flags_add_up(self):
        self.assertEqual(pb25.parse_args(["run", "x", "--block", "2", "--block", "4"]).block, [2, 4])

    def test_dry_run_prints_the_same_98_commands_and_touches_nothing(self):
        def dry_run(hash_seed):
            return subprocess.check_output(
                [sys.executable, pb25.__file__, "run", "demo", "--dry-run"], text=True,
                env=dict(os.environ, PYTHONHASHSEED=hash_seed, PYTHONDONTWRITEBYTECODE="1", HOME=str(self.root)))

        output = dry_run("1")
        self.assertEqual(len(output.splitlines()), 98)
        self.assertEqual(output, dry_run("2"))
        self.assertEqual(sorted(path.name for path in self.root.iterdir()), [".git"])

    def test_dry_run_plan_is_pinned_by_digest(self):
        clean = {key: value for key, value in os.environ.items() if key not in (*pb25.FAKED, pb25.FAKES)}
        output = subprocess.check_output([sys.executable, pb25.__file__, "run", "demo", "--dry-run"], text=True, env=clean)
        self.assertEqual(hashlib.sha256(output.encode()).hexdigest(),
                         "2217a42dfe6208cece98fc0d630fd9e8bdc5b357c20f404944846f92bbdc4d46")

    def dry_run(self, *extra):
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            status = pb25.main(["run", "demo", "--block", "4", "--dry-run", *extra], root=self.root)
        return status, stdout.getvalue(), stderr.getvalue()

    def test_dry_run_applies_the_campaign_refusals_and_touches_nothing(self):
        self.assertEqual(self.dry_run()[0], 0)
        with patch.dict(os.environ, BASH_ENV="x"):
            self.assertEqual(self.dry_run()[0], 1)
        with patch.dict(os.environ, {pb25.FAKES: ""}):
            status, out, message = self.dry_run()
        self.assertEqual((status, out), (1, ""))
        self.assertIn("PILOT_COMMAND", message)
        last = pb25.plan("demo", [4])[-1][0]
        (self.root / "results/raw" / last).mkdir(parents=True)
        status, out, message = self.dry_run()
        self.assertEqual((status, out), (1, ""))
        self.assertIn(f"refusing existing run {last}", message)
        self.assertEqual(sorted(path.name for path in self.root.iterdir()), [".git", "results"])

    def test_wrong_docker_in_the_record_stops_the_campaign(self):
        for recorded in ('{"ncpu": 6, "mem_total_bytes": 8322383872}', '{"ncpu": 8, "mem_total_bytes": 8217731072}',  # the old value is refused
                         '{"ncpu": 8, "mem_total_bytes": 4108865536}',
                         "null", "{}", "[]"):
            with self.subTest(recorded=recorded), patch.dict(os.environ, FAKE_DOCKER=recorded):
                shutil.rmtree(self.root / "results", ignore_errors=True)
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                status, message = self.run_block()
                self.assertEqual((status, len(self.calls())), (1, 1))
                self.assertIn("env.json docker is", message)

    def test_docker_check_runs_on_invalid_runs_and_earlier_invalid_runs_are_still_listed(self):
        names = [name for name, _ in pb25.plan("demo", [4])]
        wrong = '{"ncpu": 6, "mem_total_bytes": 8322383872}'
        # Run 1 is invalid and kept; run 2 records the wrong Docker: the campaign stops, the finally block still lists run 1.
        with patch.dict(os.environ, {"FAKE_INVALID": names[0], f"FAKE_DOCKER_{names[1]}": wrong}):
            status, message = self.run_block()
        self.assertEqual((status, [name for name, _ in self.calls()]), (1, names[:2]))
        self.assertIn(f"invalid runs:\n{names[0]}: k6 exit code 99\n", message)
        self.assertIn(f"pb25: {names[1]}: env.json docker is", message)
        # Records.read checks Docker on an invalid run too: it stops with the Docker message, and the run is not listed.
        shutil.rmtree(self.root / "results")
        (self.root / "calls.jsonl").unlink()
        with patch.dict(os.environ, {"FAKE_INVALID": names[0], f"FAKE_DOCKER_{names[0]}": wrong}):
            status, message = self.run_block()
        self.assertEqual((status, [name for name, _ in self.calls()]), (1, names[:1]))
        self.assertIn(f"pb25: {names[0]}: env.json docker is", message)

    def test_campaign_ignores_inherited_settings(self):
        with patch.dict(os.environ, FAULTS="x", MIN_SUCCESS="0", VUS="5", SCENARIO="pilot", RESULTS="results/pilot",
                        PROXY_CONFIG="config/proxy.compose.json", ASSIGNMENT_LOG="true"):
            self.assertEqual(self.run_block(), (0, ""))
        planned = pb25.plan("demo", [4])
        self.assertEqual([name for name, _ in self.calls()], [name for name, _ in planned])
        for (_, seen), (_, env) in zip(self.calls(), planned):
            self.assertEqual({key: seen[key] for key in env}, env)

    def test_existing_name_is_refused_before_any_run(self):
        last = pb25.plan("demo", [4])[-1][0]
        (self.root / "results/raw" / last).mkdir(parents=True)
        status, message = self.run_block()
        self.assertEqual((status, self.calls()), (1, []))
        self.assertIn(f"refusing existing run {last}", message)
        (self.root / "results/raw" / last).rmdir()
        row = dict.fromkeys(HEADER, "not_applicable")
        row["run_id"] = last
        (self.root / "results/runs.csv").write_text(f"{','.join(HEADER)}\n{','.join(row.values())}\n")
        status, message = self.run_block()
        self.assertEqual((status, self.calls()), (1, []))
        self.assertIn(f"refusing existing run {last}", message)

    def test_docker_mismatch_stops_before_the_run(self):
        self.fake_docker("6 4108865536")
        status, message = self.run_block()
        self.assertEqual((status, self.calls()), (1, []))
        self.assertIn("6 4108865536", message)
        self.assertIn(pb25.DOCKER, message)

    def test_dirty_run_inputs_stop_before_any_run(self):
        (self.root / "experiments").mkdir()
        (self.root / "experiments/untracked").touch()
        status, message = self.run_block()
        self.assertEqual((status, self.calls()), (1, []))
        self.assertIn("clean run inputs", message)

    def test_invalid_run_continues_and_exits_1(self):
        with patch.dict(os.environ, FAKE_INVALID="-rr-"):
            status, message = self.run_block()
        self.assertEqual((status, len(self.calls())), (1, 7))
        self.assertIn("demo-e01-6200-rr-b4: k6 exit code 99", message)

    def test_signal_status_stops_the_campaign(self):
        with patch.dict(os.environ, FAKE_EXIT="143"), self.assertRaises(SystemExit) as stopped:
            self.run_block()
        self.assertEqual((stopped.exception.code, len(self.calls())), (143, 1))

    def test_interrupt_stops_the_campaign(self):
        with patch.object(pb25.pb24, "wait_for_pilot", return_value=(130, pb25.pb24.signal.SIGINT)) as pilot:
            status, _ = self.run_block()
        self.assertEqual((status, pilot.call_count), (130, 1))


class RefusalBeforeChildTests(unittest.TestCase):
    def test_inherited_settings_and_fakes_are_refused_before_bash_or_the_lock(self):
        """AC-28, NFR-01, NFR-02: the refusal comes before lablock.hold starts bash, go or docker."""
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            marker = base / "marker"
            (base / "bashenv").write_text(f"touch '{marker}'\n")
            (base / "docker").write_text("#!/bin/sh\ntouch '%s'\nexit 1\n" % marker)
            (base / "docker").chmod(0o755)
            home = base / "home"
            home.mkdir()
            clean = {k: v for k, v in os.environ.items() if k not in pb25.FAKED + pb25.INHERITED + (pb25.FAKES,)}
            clean.update(HOME=str(home), PATH=f"{base}{os.pathsep}{clean['PATH']}")
            for name, value in (("BASH_ENV", str(base / "bashenv")), ("SHELLOPTS", "xtrace"), ("PILOT_COMMAND", "true")):
                with self.subTest(name=name):
                    result = subprocess.run([sys.executable, pb25.__file__, "run", "demo"], env={**clean, name: value},
                                            capture_output=True, text=True, timeout=60)
                    self.assertEqual(result.returncode, 1, result.stderr)
                    self.assertTrue(result.stderr.startswith("pb25: "), result.stderr)
                    self.assertIn(name, result.stderr)
                    self.assertFalse(marker.exists())
                    self.assertEqual(list(home.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
