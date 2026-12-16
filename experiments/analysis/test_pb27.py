"""Tests of the PB-27 plan and run driver (EV-243; AC-29, NFR-01, NFR-04, NFR-28). Nothing here starts pilot.sh, k6 or Docker."""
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
import pb27
import test_pb25
from test_pb24 import HEADER, LOAD_KEYS, init_identity_repo

PINNED_DRY_RUN = "926f7f2fbfb1bbeb1c507360119e5362ed6a02b3b61dad2af4321befaf79df77"


class PlanTests(unittest.TestCase):
    def test_counts_names_and_fixed_values(self):
        runs = pb27.plan("demo")
        self.assertEqual(len(runs), 35)
        self.assertEqual(len({name for name, _ in runs}), 35)
        self.assertEqual(Counter(env["POLICY"] for _, env in runs), dict.fromkeys(pb27.POLICIES, 5))
        self.assertEqual(runs, pb27.plan("demo"))
        for name, env in runs:
            policy, block = env["POLICY"], name.rsplit("-b", 1)[1]
            self.assertEqual(name, f"demo-e05-2940-{policy}-b{block}")
            config = "proxy-lrt-decay.json" if policy == "lrt-decay" else "proxy-weak-a.json"
            self.assertEqual(env["PROXY_CONFIG"], f"config/frozen/{config}")
            self.assertTrue((pb27.ROOT / env["PROXY_CONFIG"]).is_file())
            # E04 mix at 70% of the unequal pool (OQ-73), the half-CPU worker (WEAK=a), E04's duration and seed.
            self.assertEqual(
                [env[key] for key in ("SCENARIO", "MIX", "RATE", "DURATION", "SEED", "TARGET", "WEAK", "VUS", "WARMUP",
                                      "RESULTS", "MIN_SUCCESS", "FAULTS", "WORKER_CONFIG")],
                ["E05", "e04", "2940", "60s", "1", "http://proxy:8080", "a", "200", "30s", "results/raw", "10000", "",
                 "config/worker.json"])
            self.assertNotIn("HIGH_RATE", env)

    def test_every_block_has_the_seven_policies_in_its_own_order(self):
        runs = pb27.plan("demo")
        for block in range(1, 6):
            chunk = runs[(block - 1) * 7:block * 7]
            self.assertTrue(all(name.endswith(f"-b{block}") for name, _ in chunk))
            self.assertEqual(sorted(env["POLICY"] for _, env in chunk), sorted(pb27.POLICIES))
        self.assertGreater(len({tuple(env["POLICY"] for _, env in runs[i:i + 7]) for i in range(0, 35, 7)}), 3)

    def test_order_does_not_depend_on_the_selected_blocks(self):
        runs = pb27.plan("demo")
        self.assertEqual(pb27.plan("demo", [5, 2, 2]), [run for run in runs if run[0].endswith(("-b2", "-b5"))])
        expected = list(pb27.POLICIES)
        random.Random("pb27-1").shuffle(expected)
        self.assertEqual([env["POLICY"] for _, env in runs[:7]], expected)

    def test_passive_off_plan_is_only_halb_and_lr_on_the_passive_off_file(self):
        runs = pb27.plan("demo", [2, 4], passive_off=True)
        self.assertEqual(len(runs), 4)
        self.assertEqual(Counter(env["POLICY"] for _, env in runs), {"halb": 2, "lr": 2})
        for name, env in runs:
            self.assertRegex(name, r"^demo-e05-2940-(halb|lr)-off-b[24]$")
            self.assertEqual(env["PROXY_CONFIG"], "config/frozen/proxy-weak-a-passive-off.json")
            self.assertEqual((env["WEAK"], env["RATE"], env["SCENARIO"]), ("a", "2940", "E05"))
        self.assertFalse({name for name, _ in runs} & {name for name, _ in pb27.plan("demo")})

    def dry_run(self, hash_seed, *extra):
        clean = {key: value for key, value in os.environ.items() if key not in (*pb25.FAKED, pb25.FAKES)}
        return subprocess.check_output([sys.executable, pb27.__file__, "run", "pb27dry", "--dry-run", *extra], text=True,
                                       env=dict(clean, PYTHONHASHSEED=hash_seed, PYTHONDONTWRITEBYTECODE="1"))

    def test_dry_run_prints_35_commands_independent_of_pythonhashseed_and_is_pinned(self):
        output = self.dry_run("1")
        self.assertEqual(len(output.splitlines()), 35)
        self.assertEqual(output, self.dry_run("2"))
        self.assertEqual(hashlib.sha256(output.encode()).hexdigest(), PINNED_DRY_RUN)
        self.assertEqual(len(self.dry_run("1", "--passive-off").splitlines()), 10)


class CampaignTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        base = Path(temporary.name)
        self.root = base / "repo"
        self.root.mkdir()
        init_identity_repo(self.root)
        (base / "pilot.py").write_text(test_pb25.FAKE_PILOT)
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
            status = pb27.main(["run", "demo", "--block", "4", *extra], root=self.root)
        return status, stderr.getvalue()

    def calls(self):
        log = self.root / "calls.jsonl"
        return [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []

    def test_one_block_runs_in_plan_order_and_ignores_inherited_settings(self):
        with patch.dict(os.environ, HIGH_RATE="9999", SCENARIO="x", RATE="1", WEAK="none"):
            self.assertEqual(self.run_block(), (0, ""))
        planned = pb27.plan("demo", [4])
        self.assertEqual([name for name, _ in self.calls()], [name for name, _ in planned])
        for (_, seen), (_, env) in zip(self.calls(), planned):
            self.assertEqual({key: seen[key] for key in env}, env)  # E05 sees WEAK a and RATE 2940, never the inherited ones

    def test_passive_off_campaign_runs_only_the_matched_pair(self):
        self.assertEqual(self.run_block("--passive-off"), (0, ""))
        self.assertEqual([name for name, _ in self.calls()], [name for name, _ in pb27.plan("demo", [4], passive_off=True)])

    def test_invalid_run_continues_and_exits_1(self):
        with patch.dict(os.environ, FAKE_INVALID="-lrt-"):
            status, message = self.run_block()
        self.assertEqual((status, len(self.calls())), (1, 7))
        self.assertIn("demo-e05-2940-lrt-b4: k6 exit code 99", message)

    def test_existing_name_is_refused_before_any_run(self):
        last = pb27.plan("demo", [4])[-1][0]
        (self.root / "results/raw" / last).mkdir(parents=True)
        status, message = self.run_block()
        self.assertEqual((status, self.calls()), (1, []))
        self.assertIn(f"pb27: refusing existing run {last}", message)


if __name__ == "__main__":
    unittest.main()
