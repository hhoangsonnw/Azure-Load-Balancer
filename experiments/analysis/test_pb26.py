"""Tests of the PB-26 plan and run driver (EV-240; AC-28, NFR-01, NFR-04, NFR-05). Nothing here starts pilot.sh, k6 or Docker."""
from collections import Counter
import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import random
import shlex
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import pb25
import pb26
import test_pb25
from test_pb24 import HEADER, LOAD_KEYS, init_identity_repo

# test_pb25.FAKE_PILOT, plus the high_rate_per_s that pilot.sh writes to env.json when HIGH_RATE is set.
FAKE_PILOT = test_pb25.FAKE_PILOT.replace(
    '(folder / "env.json").write_text(',
    'if env.get("HIGH_RATE") or "FAKE_HIGH_ALL" in env:\n'
    '    load["high_rate_per_s"] = int(env.get("HIGH_RATE") or 1) + int(env.get("FAKE_HIGH_OFFSET", "0"))\n'
    '(folder / "env.json").write_text(', 1)
assert FAKE_PILOT != test_pb25.FAKE_PILOT


class PlanTests(unittest.TestCase):
    def test_counts_names_and_fixed_values(self):
        runs = pb26.plan("demo")
        envs = [env for _, env in runs]
        self.assertEqual(len(runs), 70)
        self.assertEqual(len({name for name, _ in runs}), 70)
        self.assertEqual(Counter(env["SCENARIO"] for env in envs), {"E03": 35, "E04": 35})
        self.assertEqual(Counter(env["POLICY"] for env in envs), dict.fromkeys(pb26.POLICIES, 10))
        self.assertEqual(runs, pb26.plan("demo"))
        for name, env in runs:
            e03 = env["SCENARIO"] == "E03"
            policy, block = env["POLICY"], name.rsplit("-b", 1)[1]
            self.assertEqual(name, f"demo-e03-2480-5580-{policy}-b{block}" if e03 else f"demo-e04-2400-{policy}-b{block}")
            self.assertRegex(name, r"^[a-z0-9][a-z0-9-]*$")
            config = "proxy-lrt-decay.json" if policy == "lrt-decay" else "proxy.json"
            self.assertEqual(env["PROXY_CONFIG"], f"config/frozen/{config}")
            self.assertTrue((pb26.ROOT / env["PROXY_CONFIG"]).is_file())
            self.assertEqual(
                [env[key] for key in ("MIX", "RATE", "HIGH_RATE", "DURATION", "SEED", "TARGET", "WEAK", "VUS", "WARMUP",
                                      "RESULTS", "MIN_SUCCESS", "FAULTS", "WORKER_CONFIG")],
                ["light" if e03 else "e04", "2480" if e03 else "2400", "5580" if e03 else "", "180s" if e03 else "60s", "1",
                 "http://proxy:8080", "none", "200", "30s", "results/raw", "10000", "", "config/worker.json"])

    def test_every_block_runs_e03_then_e04_each_with_its_own_order(self):
        runs = pb26.plan("demo")
        for block in range(1, 6):
            chunk = runs[(block - 1) * 14:block * 14]
            self.assertEqual([env["SCENARIO"] for _, env in chunk], ["E03"] * 7 + ["E04"] * 7)
            self.assertTrue(all(name.endswith(f"-b{block}") for name, _ in chunk))
            for part in (chunk[:7], chunk[7:]):
                self.assertEqual(sorted(env["POLICY"] for _, env in part), sorted(pb26.POLICIES))
        orders = {tuple(env["POLICY"] for _, env in runs[i:i + 7]) for i in range(0, 70, 7)}
        self.assertGreater(len(orders), 5)
        # SEED is the E04 request-mix seed: one value, never the block number or the policy-order seed.
        self.assertEqual({env["SEED"] for _, env in runs}, {"1"})

    def test_order_does_not_depend_on_the_selected_blocks(self):
        runs = pb26.plan("demo")
        self.assertEqual(pb26.plan("demo", [5, 2, 2]), [run for run in runs if run[0].endswith(("-b2", "-b5"))])
        # EV-240: the order of each (scenario, block) is the shuffle of the policies seeded with this string.
        expected = list(pb26.POLICIES)
        random.Random("pb26-e03-1").shuffle(expected)
        self.assertEqual([env["POLICY"] for _, env in runs[:7]], expected)
        # Pins the shuffle: a different order is a different experiment.
        self.assertEqual([env["POLICY"] for _, env in runs[:14]],
                         ["lrt", "halb", "wrr", "p2c", "lr", "rr", "lrt-decay", "rr", "lr", "p2c", "lrt-decay", "wrr", "halb", "lrt"])

    def dry_run(self, hash_seed):
        clean = {key: value for key, value in os.environ.items() if key not in (*pb25.FAKED, pb25.FAKES)}
        return subprocess.check_output([sys.executable, pb26.__file__, "run", "pb26dry", "--dry-run"], text=True,
                                       env=dict(clean, PYTHONHASHSEED=hash_seed, PYTHONDONTWRITEBYTECODE="1"))

    def test_dry_run_prints_70_commands_independent_of_pythonhashseed_and_is_pinned(self):
        output = self.dry_run("1")
        self.assertEqual(len(output.splitlines()), 70)
        self.assertEqual(output, self.dry_run("2"))
        self.assertEqual(hashlib.sha256(output.encode()).hexdigest(), PINNED_DRY_RUN)


PINNED_DRY_RUN = "2d0926236191af2dbb7eca4973a80a1d57cd39a3cbb0c1af1b4c59ba882e2d9e"


class CampaignTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        base = Path(temporary.name)
        self.root = base / "repo"
        self.root.mkdir()
        init_identity_repo(self.root)
        (base / "pilot.py").write_text(FAKE_PILOT)
        (base / "docker").write_text(f"#!/bin/sh\necho '{pb25.DOCKER}'\n")
        (base / "docker").chmod(0o755)
        probe = [sys.executable, "-c", 'print(\'{"ac_power": true, "load1": 0}\')']
        environment = patch.dict(os.environ, {
            pb25.FAKES: "1", "PILOT_COMMAND": shlex.join([sys.executable, str(base / "pilot.py")]),
            "HOST_PROBE": shlex.join(probe), "PATH": f"{base}{os.pathsep}{os.environ['PATH']}",
            "FAKE_LOAD_KEYS": json.dumps(LOAD_KEYS), "FAKE_HEADER": " ".join(HEADER),
        })
        environment.start()
        self.addCleanup(environment.stop)

    def run_block(self, *extra):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            status = pb26.main(["run", "demo", "--block", "4", *extra], root=self.root)
        return status, stderr.getvalue()

    def calls(self):
        log = self.root / "calls.jsonl"
        return [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []

    def test_one_block_runs_in_plan_order_and_ignores_an_inherited_high_rate(self):
        with patch.dict(os.environ, HIGH_RATE="9999", SCENARIO="x", RATE="1"):
            self.assertEqual(self.run_block(), (0, ""))
        planned = pb26.plan("demo", [4])
        self.assertEqual([name for name, _ in self.calls()], [name for name, _ in planned])
        for (_, seen), (_, env) in zip(self.calls(), planned):
            self.assertEqual({key: seen[key] for key in env}, env)  # E04 sees HIGH_RATE "", never the inherited 9999

    def test_a_recorded_high_rate_that_differs_from_the_plan_stops_the_campaign(self):
        with patch.dict(os.environ, FAKE_HIGH_OFFSET="1"):
            status, message = self.run_block()
        self.assertEqual((status, len(self.calls())), (1, 1))
        self.assertIn("env.json high_rate_per_s 5581 differs from the plan", message)

    def test_a_high_rate_recorded_for_an_e04_run_stops_the_campaign(self):
        with patch.dict(os.environ, FAKE_HIGH_ALL="1"):  # the fake pilot also writes high_rate_per_s 1 for E04
            status, message = self.run_block()
        self.assertEqual((status, len(self.calls())), (1, 8))  # seven E03 runs, then the first E04 run
        self.assertIn("demo-e04-2400-", message)
        self.assertIn("env.json high_rate_per_s 1 differs from the plan", message)

    def test_invalid_run_continues_and_exits_1(self):
        with patch.dict(os.environ, FAKE_INVALID="-lrt-"):
            status, message = self.run_block()
        self.assertEqual((status, len(self.calls())), (1, 14))
        self.assertIn("demo-e04-2400-lrt-b4: k6 exit code 99", message)

    def test_existing_name_is_refused_before_any_run(self):
        last = pb26.plan("demo", [4])[-1][0]
        (self.root / "results/raw" / last).mkdir(parents=True)
        status, message = self.run_block()
        self.assertEqual((status, self.calls()), (1, []))
        self.assertIn(f"pb26: refusing existing run {last}", message)

    def test_fakes_and_inherited_shell_settings_are_refused_outside_tests(self):
        with patch.dict(os.environ, {pb25.FAKES: ""}):
            self.assertIn("PILOT_COMMAND", self.run_block("--dry-run")[1])
        with patch.dict(os.environ, BASH_ENV="x"):
            self.assertIn("BASH_ENV", self.run_block("--dry-run")[1])


class RefusalBeforeChildTests(unittest.TestCase):
    def test_inherited_settings_and_fakes_are_refused_before_bash_or_the_lock(self):
        """AC-28, NFR-01: pb26.py as a script refuses them before lablock.hold starts bash, go or docker."""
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
                    result = subprocess.run([sys.executable, pb26.__file__, "run", "demo"], env={**clean, name: value},
                                            capture_output=True, text=True, timeout=60)
                    self.assertEqual(result.returncode, 1, result.stderr)
                    self.assertTrue(result.stderr.startswith("pb26: "), result.stderr)
                    self.assertIn(name, result.stderr)
                    self.assertFalse(marker.exists())
                    self.assertEqual(list(home.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
