"""Adversarial tests for PB-26 (EV-240; AC-28, NFR-01, NFR-04, NFR-05): the spike path, the driver and the report.

One group per claim of the must-be-proven list; the claim number is in the class name (Claim1 ... Claim6).
A claim found false is a test named test_BROKEN_* and marked expectedFailure with the input that breaks it in its
docstring. The test states what the claim requires; when production code is fixed it turns into an unexpected
success, and the marker must be removed then.

Nothing here runs a pilot, a campaign, Docker or a lab lock. pilot.sh runs only up to its validation, with go and docker
stubs that fail loudly. k6 runs only offline: `k6 inspect`, a one-iteration expression check, and (PB26_SLOW=1 only,
about 3 minutes) one real run of pilot.js against a local stub server.
"""
import contextlib
import hashlib
import io
import itertools
import json
import math
import os
from pathlib import Path
import random
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

import pb24
import pb25
import pb26
import pb26_report
import test_pb25
import test_pb26
import test_pb26_report as tr

ROOT = pb25.ROOT
HERE = Path(__file__).resolve().parent
PILOT_SH = ROOT / "experiments/pilot.sh"
PILOT_JS = ROOT / "experiments/k6/pilot.js"
BASE = {"RATE": "2480", "VUS": "200", "DURATION": "180s", "SCENARIO": "E03", "HIGH_RATE": "5580"}
K6 = shutil.which("k6")
STAGES = [("1m0s", 2480), ("1s", 5580), ("59s", 5580), ("1s", 2480), ("59s", 2480)]


def clean_env(**extra):
    env = {k: v for k, v in os.environ.items() if k not in (*pb25.FAKED, *pb25.INHERITED, pb25.FAKES, "HIGH_RATE")}
    env.update(PYTHONDONTWRITEBYTECODE="1")
    return dict(env, **extra)


# ---------------------------------------------------------------------------------------------------------------
# Claim 1: an ambient HIGH_RATE never changes any run.
# ---------------------------------------------------------------------------------------------------------------
class Claim1AmbientHighRate(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.home = tempfile.TemporaryDirectory()
        cls.addClassCleanup(cls.home.cleanup)
        cls.stubs = Path(cls.home.name) / "stubs"
        cls.stubs.mkdir()
        for name in ("go", "docker"):  # reached only if pilot.sh got past all its validation
            (cls.stubs / name).write_text("#!/bin/sh\necho 'stub: pilot.sh got past its validation' >&2\nexit 99\n")
            (cls.stubs / name).chmod(0o755)

    def pilot(self, base=BASE, **env):
        done = subprocess.run(["/bin/bash", str(PILOT_SH), "x"], capture_output=True, text=True, timeout=60,
                              env={"PATH": f"{self.stubs}:/usr/bin:/bin", "HOME": self.home.name, **base, **env})
        return done.returncode, done.stderr

    def refused(self, message, **env):
        status, stderr = self.pilot(**env)
        self.assertEqual(status, 2, stderr)
        self.assertIn(message, stderr)
        self.assertNotIn("stub:", stderr)

    def accepted(self, **env):
        status, stderr = self.pilot(**env)
        self.assertIn("stub:", stderr, f"refused: {stderr}")

    def test_c1_odd_high_rate_spellings_are_refused(self):
        for value in ("+5580", "5580.0", " 5580", "5580 ", "5580\n", "\t5580", "0x15CC", "1e4", "5,580", "٥٥٨٠", "-0", "00",
                      "0180s", "5580s", "5580\x00"[:4] + "a"):
            with self.subTest(value=value):
                self.refused("HIGH_RATE must be a positive integer", HIGH_RATE=value)

    def test_c1_scenario_must_be_exactly_E03(self):
        for scenario in ("e03", "E03 ", " E03", "E030", "E03\n", "E3", "E03.1", "E04", "pilot", "benchmark"):
            with self.subTest(scenario=scenario):
                self.refused("HIGH_RATE is only for SCENARIO=E03", SCENARIO=scenario)
        base = {k: v for k, v in BASE.items() if k != "SCENARIO"}
        status, stderr = self.pilot(base)  # SCENARIO unset: the default is `pilot`
        self.assertEqual((status, "HIGH_RATE is only for SCENARIO=E03" in stderr), (2, True), stderr)

    def test_c1_duration_must_be_exactly_180_seconds_with_a_spike(self):
        for duration in ("180", "180s ", "181s", "179s", "3m", "1800s", "0s", "18s"):
            with self.subTest(duration=duration):
                status, stderr = self.pilot(DURATION=duration)
                self.assertEqual(status, 2, stderr)
                self.assertNotIn("stub:", stderr)
        for duration in ("180s", "0180s", "000180s"):  # 10# stops 0180 from being read as octal
            with self.subTest(duration=duration):
                self.accepted(DURATION=duration)

    def test_c1_high_rate_must_exceed_rate_even_with_leading_zeros_and_octal_look_alikes(self):
        for high, rate in (("05580", "05580"), ("05579", "05580"), ("0005580", "5580"), ("010", "010"),
                           ("9", "010"),  # octal 010 is 8: 9 would pass if RATE were read as octal
                           ("08", "9"), ("0000002479", "2480"), ("2480", "002480")):
            with self.subTest(high=high, rate=rate):
                self.refused("HIGH_RATE must be greater than RATE", HIGH_RATE=high, RATE=rate)
        for high, rate in (("05581", "05580"), ("010", "09"), ("00000005580", "0000002480")):
            with self.subTest(high=high, rate=rate):
                self.accepted(HIGH_RATE=high, RATE=rate)

    def test_c1_empty_high_rate_is_unset_whatever_the_scenario(self):
        for scenario in ("E03", "E04", "pilot", "e03"):
            with self.subTest(scenario=scenario):
                self.accepted(HIGH_RATE="", SCENARIO=scenario, DURATION="60s")

    @unittest.skipUnless(K6, "k6 is required to inspect pilot.js")
    def test_c1_accepted_leading_zero_values_reach_k6_as_exactly_the_plan_stage_list(self):
        """pilot.sh passes RATE, HIGH_RATE, WARMUP and DURATION to k6 as written: k6 must read them as decimals."""
        for high, rate, warmup, duration in (("05580", "02480", "030s", "0180s"), ("00005580", "000002480", "0030s", "00180s"),
                                             ("5580", "2480", "30s", "180s")):
            with self.subTest(high=high, rate=rate, warmup=warmup, duration=duration):
                self.accepted(HIGH_RATE=high, RATE=rate, WARMUP=warmup, DURATION=duration)
                scenarios = k6_options(HIGH_RATE=high, RATE=rate, WARMUP=warmup, DURATION=duration)["scenarios"]
                measure = scenarios["measure"]
                self.assertEqual(measure["executor"], "ramping-arrival-rate")
                self.assertEqual([(stage["duration"], stage["target"]) for stage in measure["stages"]], STAGES)
                self.assertEqual((measure["startRate"], measure["startTime"], scenarios["warmup"]["rate"],
                                  scenarios["warmup"]["duration"]), (2480, "30s", 2480, "30s"))

    @unittest.expectedFailure
    def test_BROKEN_c1_a_huge_high_rate_is_not_refused_because_bash_arithmetic_wraps(self):
        """BROKEN: HIGH_RATE=18446744073709557196 (2**64 + 5580) passes pilot.sh: ((10#$HIGH_RATE > 10#$RATE)) wraps to
        5580 > 2480. 99999999999999999999 and RATE=18446744073709551616 (wraps to 0) pass too. pilot.sh starts the lab and
        then k6 dies on the number ("cannot unmarshal number 18446744073709556000"), so the run is lost late, not
        refused up front. The claim needs every accepted value to be a plan stage list; this one is not."""
        for env in ({"HIGH_RATE": "18446744073709557196"}, {"HIGH_RATE": "99999999999999999999"},
                    {"HIGH_RATE": "5580", "RATE": "18446744073709551616"}):
            with self.subTest(env=env):
                status, stderr = self.pilot(**env)
                self.assertEqual(status, 2, stderr)

    @unittest.skipUnless(K6, "k6 is required to inspect pilot.js")
    def test_c1_k6_fails_loudly_on_a_nonsense_high_rate_it_is_never_silently_a_different_plan(self):
        for value in ("abc", "18446744073709557196"):  # what pilot.sh would pass if its validation were bypassed
            with self.subTest(value=value):
                done = subprocess.run([K6, "inspect", *k6_args(HIGH_RATE=value), str(PILOT_JS)], capture_output=True,
                                      text=True, timeout=60, env=dict(os.environ, K6_NO_USAGE_REPORT="true"))
                self.assertNotEqual(done.returncode, 0)

    def test_c1_every_variable_pilot_sh_reads_is_pinned_by_the_plan_of_both_scenarios(self):
        read = set(re.findall(r"\$\{([A-Z][A-Z_0-9]*)[-:=]", PILOT_SH.read_text()))
        self.assertIn("HIGH_RATE", read)
        for name, env in pb26.plan("demo"):
            self.assertEqual(read - set(env), set(), f"{name}: an inherited variable could change this run")

    def test_c1_pb26_pins_high_rate_in_every_child_environment_whatever_the_ambient_value(self):
        for ambient in ("5580", "05580", " 5580", "+5580", "1", "abc", ""):
            with self.subTest(ambient=ambient), patch.dict(os.environ, HIGH_RATE=ambient, SCENARIO="E03", DURATION="0180s"):
                for name, env in pb26.plan("demo"):
                    child = dict(os.environ, **env)  # what pb24.Records.pilot passes to the child
                    self.assertEqual(child["HIGH_RATE"], "5580" if "-e03-" in name else "")
                    self.assertEqual(child["SCENARIO"], "E03" if "-e03-" in name else "E04")
                    self.assertEqual(child["DURATION"], "180s" if "-e03-" in name else "60s")

    def test_c1_an_e04_run_with_an_empty_high_rate_is_never_a_spike_in_pilot_sh(self):
        for name, env in pb26.plan("demo", [1]):
            if env["SCENARIO"] == "E04":
                self.assertEqual(env["HIGH_RATE"], "")
                status, stderr = self.pilot(RATE=env["RATE"], DURATION=env["DURATION"], SCENARIO=env["SCENARIO"],
                                            HIGH_RATE=env["HIGH_RATE"], MIX=env["MIX"], SEED=env["SEED"])
                self.assertIn("stub:", stderr)  # got through validation as a plain run

    def test_c1_pb25_runs_with_an_exported_high_rate_are_refused_by_pilot_sh(self):
        """pb25.py pins no HIGH_RATE; its SCENARIO is E01 or E02, never E03, so pilot.sh must refuse every run."""
        seen = set()
        for name, env in pb25.plan("demo"):
            self.assertNotIn("HIGH_RATE", env)
            key = (env["SCENARIO"], env["RATE"], env["DURATION"])
            if key not in seen:
                seen.add(key)
                for high in ("5580", "99999"):  # 5580 is below the E01 and E02 rates 6200 and up: refused on the rate rule instead
                    with self.subTest(run=name, high=high):
                        status, stderr = self.pilot(HIGH_RATE=high, RATE=env["RATE"], DURATION=env["DURATION"], SCENARIO=env["SCENARIO"])
                        self.assertEqual(status, 2, stderr)
                        self.assertNotIn("stub:", stderr)
                        if high == "99999":
                            self.assertIn("HIGH_RATE is only for SCENARIO=E03", stderr)
        self.assertEqual({key[0] for key in seen}, {"E01", "E02"})

    def wrapper(self, directory, log):
        """A PILOT_COMMAND that runs the real pilot.sh up to its validation and logs what it said."""
        script = Path(directory) / "pilot"
        script.write_text(f"#!/bin/bash\nout=$(PATH={self.stubs}:/usr/bin:/bin /bin/bash {PILOT_SH} \"$@\" 2>&1); status=$?\n"
                          f"printf 'HIGH_RATE=%s SCENARIO=%s :: %s\\n' \"$HIGH_RATE\" \"$SCENARIO\" \"${{out%%$'\\n'*}}\" >> {log}\nexit $status\n")
        script.chmod(0o755)
        return script

    @staticmethod
    def refused_or_unchanged(line):
        """A wrapper log line: pilot.sh refused the run, or it received no HIGH_RATE (a plain run, as if it were not exported)."""
        return line.startswith("HIGH_RATE= ") or "stub:" not in line

    def benchmark(self, **env):
        """experiments/benchmark.sh with the wrapper as its pilot; returns (status, [one log line per policy], stderr)."""
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "log"
            go = {name: subprocess.check_output(["go", "env", name], text=True).strip() for name in ("GOCACHE", "GOMODCACHE", "GOPATH")}
            done = subprocess.run(["bash", str(ROOT / "experiments/benchmark.sh"), "adv"], capture_output=True, text=True, timeout=300,
                                  cwd=ROOT, env=clean_env(HOME=directory, PILOT_COMMAND=str(self.wrapper(directory, log)), **go,
                                                          **{"RATE": "1", "VUS": "1", "DURATION": "1s", **env}))
            return done.returncode, (log.read_text().splitlines() if log.exists() else []), done.stderr

    @unittest.skipUnless(shutil.which("go"), "go builds the lab lock")
    def test_c1_benchmark_with_an_exported_high_rate_is_refused_for_every_policy(self):
        status, lines, stderr = self.benchmark(HIGH_RATE="5580")
        self.assertEqual(len(lines), 6, stderr)
        self.assertTrue(all(self.refused_or_unchanged(line) for line in lines), lines)
        self.assertTrue(all("HIGH_RATE is only for SCENARIO=E03" in line for line in lines), lines)  # today: refused, not unchanged

    @unittest.skipUnless(shutil.which("go"), "go builds the lab lock")
    @unittest.expectedFailure
    def test_BROKEN_c1_benchmark_with_an_exported_e03_spike_setup_runs_spikes(self):
        """BROKEN (needs four exported variables): SCENARIO=E03 HIGH_RATE=5580 RATE=2480 DURATION=180s, the setup for a
        by-hand E03 run, left in the shell. benchmark.sh keeps SCENARIO and HIGH_RATE and forces only MIX=e04, so all six
        policy runs pass pilot.sh's validation and would be e04 spikes. The claim says refused or unchanged."""
        status, lines, stderr = self.benchmark(HIGH_RATE="5580", SCENARIO="E03", DURATION="180s", RATE="2480")
        self.assertEqual(len(lines), 6, stderr)
        self.assertTrue(all(self.refused_or_unchanged(line) for line in lines), f"pilot.sh printed {lines}")

    @unittest.skipUnless(shutil.which("go"), "go builds the lab lock")
    def test_c1_climb_with_an_exported_high_rate_is_refused_at_its_first_step_and_concludes_nothing(self):
        """climb.sh runs in a temporary copy of the tree (a climb writes results/pilot under its own root). Its first pilot
        call (rate 100) is refused by pilot.sh: SCENARIO is the lower-case prefix, never E03. The climb must then stop with
        an error, not conclude `sustainable_rate=none` with exit 0. An upper-case prefix is a usage error."""
        with tempfile.TemporaryDirectory() as directory:
            tree = Path(directory) / "tree"
            for item in ("experiments/climb.sh", "experiments/lab-lock.sh", "go.mod", "cmd/lablock", "internal/lablock"):
                (tree / item).parent.mkdir(parents=True, exist_ok=True)
                (shutil.copytree if (ROOT / item).is_dir() else shutil.copy)(ROOT / item, tree / item)
            log = Path(directory) / "log"
            go = {name: subprocess.check_output(["go", "env", name], text=True).strip() for name in ("GOCACHE", "GOMODCACHE", "GOPATH")}
            env = clean_env(HOME=directory, PILOT_COMMAND=str(self.wrapper(directory, log)), HIGH_RATE="5580", **go)
            done = subprocess.run(["bash", str(tree / "experiments/climb.sh"), "pool", "three"], capture_output=True, text=True,
                                  timeout=300, cwd=tree, env=env)
            self.assertNotEqual(done.returncode, 0, done.stdout)
            self.assertNotIn("sustainable_rate", done.stdout)
            self.assertIn("No unique CSV row", done.stderr)
            lines = log.read_text().splitlines()
            self.assertEqual(len(lines), 1)  # one refused step, then the climb stopped
            self.assertIn("HIGH_RATE is only for SCENARIO=E03", lines[0])
            upper = subprocess.run(["bash", str(tree / "experiments/climb.sh"), "E03", "three"], capture_output=True, text=True,
                                   timeout=60, cwd=tree, env=env)
            self.assertEqual((upper.returncode, "Usage" in upper.stderr), (2, True), upper.stderr)


def k6_args(**extra):
    env = {"TARGET": "http://proxy:8080", "MIX": "light", "SEED": "1", "RATE": "2480", "WARMUP": "30s", "DURATION": "180s",
           "VUS": "200", "MIN_SUCCESS": "10000", **extra}
    return [item for key, value in env.items() for item in ("-e", f"{key}={value}")]


def k6_options(**extra):
    return json.loads(subprocess.check_output([K6, "inspect", *k6_args(**extra), str(PILOT_JS)], text=True, timeout=60,
                                               env=dict(os.environ, K6_NO_USAGE_REPORT="true")))


# ---------------------------------------------------------------------------------------------------------------
# Claim 2: refusals before any run, guards before any child process, a stopped campaign names its invalid runs.
# ---------------------------------------------------------------------------------------------------------------
# Like test_pb26.FAKE_PILOT; DIE_AT=<run name> DIE_CODE=<n> makes that run exit with n before it writes anything.
FAKE_PILOT = ("import os, sys\n"
              "if os.environ.get('DIE_AT') == sys.argv[1]:\n    sys.exit(int(os.environ['DIE_CODE']))\n" + test_pb26.FAKE_PILOT)


class CampaignCase(unittest.TestCase):
    def setUp(self):
        with patch.object(test_pb26, "FAKE_PILOT", FAKE_PILOT):
            test_pb26.CampaignTests.setUp(self)
        self.enterContext(contextlib.redirect_stdout(io.StringIO()))  # the driver prints each command

    run_block = test_pb26.CampaignTests.run_block
    calls = test_pb26.CampaignTests.calls

    def first_names(self):
        return [name for name, _ in pb26.plan("demo", [4])]


class Claim2Refusals(CampaignCase):
    def leftover(self, name, kind):
        raw = self.root / "results/raw"
        raw.mkdir(parents=True, exist_ok=True)
        if kind == "folder":
            (raw / name).mkdir()
        elif kind == "file":
            (raw / name).write_text("x")
        elif kind == "driver log":
            (raw / f"{name}.driver.log").write_text("x")
        elif kind == "bare dot":
            (raw / f"{name}.").write_text("x")
        elif kind == "dangling link":
            (raw / f"{name}.k6.json").symlink_to(self.root / "nowhere")
        elif kind == "hidden extension":
            (raw / f"{name}.tar.gz").write_text("x")
        elif kind == "csv row":
            row = dict.fromkeys(test_pb26.HEADER, "not_applicable")
            row["run_id"] = name
            (self.root / "results/runs.csv").write_text(" ".join(test_pb26.HEADER).replace(" ", ",") + "\n"
                                                         + ",".join(row[key] for key in test_pb26.HEADER) + "\n")

    def test_c2_any_leftover_of_any_run_refuses_before_the_first_run_and_in_dry_run(self):
        names = self.first_names()
        kinds = ("folder", "file", "driver log", "bare dot", "dangling link", "hidden extension", "csv row")
        for name in (names[0], names[len(names) // 2], names[-1]):  # the first, a middle and the last run of the block
            for kind in kinds:
                for extra in ((), ("--dry-run",)):
                    with self.subTest(name=name, kind=kind, extra=extra):
                        shutil.rmtree(self.root / "results", ignore_errors=True)
                        self.leftover(name, kind)
                        status, message = self.run_block(*extra)
                        self.assertEqual((status, self.calls()), (1, []), message)
                        self.assertIn(f"pb26: refusing existing run {name}", message)

    def test_c2_a_leftover_of_an_unselected_block_or_of_another_prefix_does_not_refuse(self):
        raw = self.root / "results/raw"
        raw.mkdir(parents=True)
        (raw / "demo-e03-2480-5580-rr-b3").mkdir()  # block 3 is not selected
        (raw / "other-e03-2480-5580-rr-b4").mkdir()
        (raw / "demo-e03-2480-5580-rr-b4x").mkdir()  # not a stem of any planned name
        status, message = self.run_block("--dry-run")
        self.assertEqual((status, message), (0, ""))

    def test_c2_the_name_check_covers_the_whole_selection_not_only_the_first_blocks(self):
        raw = self.root / "results/raw"
        raw.mkdir(parents=True)
        (raw / pb26.plan("demo", [5])[-1][0]).mkdir()
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            status = pb26.main(["run", "demo", "--block", "4", "5"], root=self.root)
        self.assertEqual((status, self.calls()), (1, []), stderr.getvalue())

    def test_c2_the_guards_run_before_any_child_process_and_before_the_plan_is_touched(self):
        """pb26.main in process: a Popen, run or check_output before the refusal would be seen."""
        def child(*args, **kwargs):
            raise AssertionError(f"a child process started before the guards: {args}")

        names = ("BASH_ENV", "ENV", "SHELLOPTS", "BASHOPTS", "DOCKER_DEFAULT_PLATFORM", "BASH_FUNC_x%%", "BASH_FUNC_",
                 "PILOT_COMMAND", "HOST_PROBE")
        for name in names:
            for value in ("x", ""):  # an empty value still counts
                with self.subTest(name=name, value=value), patch.dict(os.environ):
                    for fake in (*pb25.FAKED, pb25.FAKES):
                        os.environ.pop(fake, None)
                    os.environ[name] = value
                    with patch.object(subprocess, "Popen", child), patch.object(subprocess, "run", child), \
                            patch.object(subprocess, "check_output", child), patch.object(subprocess, "call", child):
                        status, message = self.run_block()
                    self.assertEqual((status, self.calls()), (1, []), message)
                    self.assertIn(name, message)

    def test_c2_the_script_refuses_every_inherited_setting_before_bash_docker_or_the_lock(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            marker = base / "marker"
            (base / "bashenv").write_text(f"touch '{marker}'\n")
            for tool in ("docker", "bash", "go", "git"):  # any of them started first would leave the marker
                (base / tool).write_text("#!/bin/sh\ntouch '%s'\nexit 1\n" % marker)
                (base / tool).chmod(0o755)
            home = base / "home"
            home.mkdir()
            env = clean_env(HOME=str(home), PATH=f"{base}{os.pathsep}{os.environ['PATH']}")
            cases = [("BASH_ENV", str(base / "bashenv")), ("BASH_ENV", ""), ("ENV", str(base / "bashenv")), ("BASHOPTS", "xpg_echo"),
                     ("DOCKER_DEFAULT_PLATFORM", "linux/amd64"), ("BASH_FUNC_docker%%", "() { touch marker; }"),
                     ("HOST_PROBE", "true"), ("PILOT_COMMAND", "true")]
            for name, value in cases:
                for extra in ((), ("--dry-run",), ("--block", "1", "--dry-run")):
                    with self.subTest(name=name, extra=extra):
                        done = subprocess.run([sys.executable, str(HERE / "pb26.py"), "run", "demo", *extra], capture_output=True,
                                              text=True, timeout=60, env={**env, name: value})
                        self.assertEqual(done.returncode, 1, done.stderr)
                        self.assertTrue(done.stderr.startswith("pb26: "), done.stderr)
                        self.assertIn(name, done.stderr)
                        self.assertEqual(done.stdout, "")  # a dry run prints no command after a refusal
                        self.assertFalse(marker.exists())
                        self.assertEqual(list(home.iterdir()), [])  # no lab lock directory

    def test_c2_report_takes_no_lock_and_runs_no_guard(self):
        """A report must work while a campaign holds the lock; BASH_ENV is not even looked at (it starts no process)."""
        with tempfile.TemporaryDirectory() as temporary:
            home = Path(temporary) / "home"
            home.mkdir()
            done = subprocess.run([sys.executable, str(HERE / "pb26.py"), "report", "demo", "--results", temporary], capture_output=True,
                                  text=True, timeout=60, env=clean_env(HOME=str(home), BASH_ENV="/nonexistent"))
            self.assertEqual(done.returncode, 1)  # no run folders: a record problem, not a guard
            self.assertNotIn("Traceback", done.stderr)
            self.assertEqual(list(home.iterdir()), [])


class Claim2StoppedCampaign(CampaignCase):
    def stopped(self, main, plan, code, invalid_at=0, die_at=1):
        """Run one block where run `invalid_at` is invalid and run `die_at` exits with `code`; return (outcome, stderr)."""
        names = [name for name, _ in plan("demo", [4])]
        stderr = io.StringIO()
        with patch.dict(os.environ, FAKE_INVALID=names[invalid_at], DIE_AT=names[die_at], DIE_CODE=str(code)):
            with contextlib.redirect_stderr(stderr):
                try:
                    outcome = main(["run", "demo", "--block", "4"], root=self.root)
                except SystemExit as stop:
                    outcome = f"SystemExit({stop.code})"
        shutil.rmtree(self.root / "results")
        (self.root / "calls.jsonl").unlink(missing_ok=True)
        return outcome, stderr.getvalue(), names

    def test_c2_a_stopped_campaign_prints_the_invalid_list_and_exits_like_pb25(self):
        for code in (129, 130, 143, 3, 99):
            with self.subTest(pilot_exit=code):
                old, old_message, old_names = self.stopped(pb25.main, pb25.plan, code)
                new, message, names = self.stopped(pb26.main, pb26.plan, code)
                self.assertEqual(new, old)
                self.assertIn(f"invalid runs:\n{names[0]}: k6 exit code 99", message)
                self.assertIn(f"invalid runs:\n{old_names[0]}: k6 exit code 99", old_message)
                if isinstance(new, str):
                    self.assertEqual(new, f"SystemExit({code})")
                else:
                    self.assertEqual(new, 1)
                    self.assertIn(f"pb26: {names[1]}", message)  # a pilot that died without a record

    def test_c2_ctrl_c_prints_the_invalid_list_and_exits_130(self):
        real, calls = pb24.wait_for_pilot, []

        def interrupt_second(*args, **kwargs):
            calls.append(1)
            return (0, signal.SIGINT) if len(calls) == 2 else real(*args, **kwargs)

        names = self.first_names()
        stderr = io.StringIO()
        with patch.dict(os.environ, FAKE_INVALID=names[0]), patch.object(pb24, "wait_for_pilot", interrupt_second), \
                contextlib.redirect_stderr(stderr):
            status = pb26.main(["run", "demo", "--block", "4"], root=self.root)
        self.assertEqual(status, 130)
        self.assertIn(f"invalid runs:\n{names[0]}: k6 exit code 99", stderr.getvalue())

    def test_c2_a_record_problem_after_an_invalid_run_still_prints_the_list(self):
        names = self.first_names()
        stderr = io.StringIO()
        with patch.dict(os.environ, FAKE_INVALID=names[0], FAKE_HIGH_ALL="1"), contextlib.redirect_stderr(stderr):
            status = pb26.main(["run", "demo", "--block", "4"], root=self.root)
        message = stderr.getvalue()
        self.assertEqual(status, 1)
        self.assertLess(message.index("invalid runs:"), message.index("differs from the plan"))
        self.assertIn(f"{names[0]}: k6 exit code 99", message)

    def test_c2_an_exit_zero_with_an_invalid_record_stops_the_campaign_like_pb25(self):
        names = self.first_names()
        for main in (pb25.main, pb26.main):
            with self.subTest(main=main.__module__):
                real = pb24.wait_for_pilot
                stderr = io.StringIO()
                with patch.dict(os.environ, FAKE_INVALID=pb25.plan("demo", [4])[0][0] if main is pb25.main else names[0]), \
                        patch.object(pb24, "wait_for_pilot", lambda *a, **k: (lambda r: (0, r[1]))(real(*a, **k))), \
                        contextlib.redirect_stderr(stderr):
                    status = main(["run", "demo", "--block", "4"], root=self.root)
                shutil.rmtree(self.root / "results")
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                self.assertEqual(status, 1)
                self.assertIn("pilot exited 0 despite an invalid record", stderr.getvalue())


# ---------------------------------------------------------------------------------------------------------------
# Claim 3: the plan is deterministic.
# ---------------------------------------------------------------------------------------------------------------
class Claim3Plan(unittest.TestCase):
    def test_c3_the_plan_is_identical_across_hash_seeds_and_interpreter_runs(self):
        code = "import json, pb26; print(json.dumps(pb26.plan('demo'), sort_keys=False))"
        outputs = {seed: subprocess.check_output([sys.executable, "-c", code], text=True, cwd=HERE,
                                                 env=clean_env(PYTHONHASHSEED=seed)) for seed in ("0", "1", "7", "4242", "random")}
        self.assertEqual(len(set(outputs.values())), 1)
        self.assertEqual(json.loads(outputs["0"]), [[name, env] for name, env in pb26.plan("demo")])

    def test_c3_every_block_selection_is_the_matching_slice_of_the_full_plan_in_block_order(self):
        full = pb26.plan("demo")
        for size in range(1, 6):
            for blocks in itertools.combinations(range(1, 6), size):
                for given in (blocks, blocks[::-1], blocks + blocks[:1]):
                    with self.subTest(given=given):
                        self.assertEqual(pb26.plan("demo", given), [run for run in full if int(run[0].rsplit("-b", 1)[1]) in blocks])

    def test_c3_dry_run_of_any_selection_is_a_subset_of_the_full_dry_run_independent_of_the_hash_seed(self):
        def dry_run(*extra, seed="1"):
            return subprocess.check_output([sys.executable, str(HERE / "pb26.py"), "run", "pb26adv", "--dry-run", *extra], text=True,
                                           env=clean_env(PYTHONHASHSEED=seed)).splitlines()

        full = dry_run()
        self.assertEqual(full, dry_run(seed="random"))
        for extra in (("--block", "3"), ("--block", "5", "2", "2"), ("--block", "4", "--block", "1"), ("--block", "1", "2", "3", "4", "5")):
            with self.subTest(extra=extra):
                blocks = {int(b) for b in extra if b.isdigit()}
                selected = dry_run(*extra, seed="9")
                self.assertEqual(selected, [line for line in full if int(re.search(r"-b(\d)\b", line).group(1)) in blocks])

    def test_c3_invalid_block_numbers_are_rejected_before_any_plan(self):
        for blocks in (["0"], ["6"], ["-1"], ["x"], ["1", "6"]):
            with self.subTest(blocks=blocks), contextlib.redirect_stderr(io.StringIO()):
                with self.assertRaises(SystemExit) as stop:
                    pb26.parse_args(["run", "demo", "--block", *blocks])
                self.assertEqual(stop.exception.code, 2)

    def test_c3_e04_seed_is_one_for_every_block_and_policy_and_never_the_shuffle_seed(self):
        for block in range(1, 6):
            for name, env in pb26.plan("demo", [block]):
                self.assertEqual(env["SEED"], "1", name)
        self.assertEqual({env["SEED"] for _, env in pb26.plan("demo")}, {"1"})

    def test_c3_policy_order_is_the_shuffle_of_the_documented_seed_string_per_scenario_and_block(self):
        """experiments/README.md: shuffled with the seed string `pb26-<e03|e04>-<block>`, from the plan's policy order."""
        self.assertIn("`pb26-<e03|e04>-<block>`", (ROOT / "experiments/README.md").read_text())
        runs = pb26.plan("demo")
        for block in range(1, 6):
            for index, scenario in enumerate(("e03", "e04")):
                expected = list(pb25.POLICIES)
                random.Random(f"pb26-{scenario}-{block}").shuffle(expected)
                chunk = runs[(block - 1) * 14 + index * 7:(block - 1) * 14 + index * 7 + 7]
                self.assertEqual([env["POLICY"] for _, env in chunk], expected, (scenario, block))
                self.assertTrue(all(f"-{scenario}-" in name for name, _ in chunk))

    def test_c3_the_prefix_changes_only_the_names(self):
        a, b = pb26.plan("aaa"), pb26.plan("bbb")
        self.assertEqual([env for _, env in a], [env for _, env in b])
        self.assertEqual([name.replace("aaa", "bbb", 1) for name, _ in a], [name for name, _ in b])

    def test_c3_no_duplicate_names_and_no_collision_with_pb25_for_any_prefix_pair(self):
        prefixes = ("demo", "e01", "e03", "e04", "p", "p-e03", "p-e03-2480", "p-e03-2480-5580", "p-e01-6200", "b1", "rr", "lrt", "lrt-decay")
        names26 = {prefix: [name for name, _ in pb26.plan(prefix)] for prefix in prefixes}
        names25 = {prefix: [name for name, _ in pb25.plan(prefix)] for prefix in prefixes}
        for prefix in prefixes:
            self.assertEqual(len(names26[prefix]), len(set(names26[prefix])), prefix)
            for name in names26[prefix]:
                self.assertRegex(name, r"^[a-z0-9][a-z0-9-]*$")
        taken25 = {name: prefix for prefix, names in names25.items() for name in names}
        for first, second in itertools.product(prefixes, repeat=2):
            self.assertEqual(set(names26[first]) & set(names25[second]), set(), (first, second))
            if first != second:
                self.assertEqual(set(names26[first]) & set(names26[second]), set(), (first, second))
        self.assertEqual(len(taken25), 98 * len(prefixes))

    def test_c3_the_report_never_mistakes_a_pb25_folder_for_a_pb26_run(self):
        for name in ("p1-e01-6200-rr-b1", "p1-e02-3100-lrt-decay-b2", "p1-e04-2400-5580-rr-b1x"):
            self.assertIsNone(pb26_report.parse_name("p1", name), name)
        with tempfile.TemporaryDirectory() as directory:  # parses, but is no run of the plan: a record problem, never counted
            results = Path(directory)
            tr.write_runs(results, "p1", [1])
            for name in ("p1-e03-6200-rr-b1", "p1-e04-2400-5580-rr-b1", "p1-e03-2480-rr-b1"):
                (results / name).mkdir()
            problems = []
            runs = pb26_report.collect("p1", results, pb26.plan, problems)
            self.assertEqual(len(runs), 14)
            self.assertEqual(sorted(problems), sorted(f"{name}: not a run of the plan, ignored" for name in
                                                      ("p1-e03-6200-rr-b1", "p1-e04-2400-5580-rr-b1", "p1-e03-2480-rr-b1")))
        self.assertEqual(pb26_report.parse_name("p1", "p1-e03-2480-5580-lrt-decay-b5"), dict(scenario="e03", policy="lrt-decay", block=5))


# ---------------------------------------------------------------------------------------------------------------
# Claim 4: the report.
# ---------------------------------------------------------------------------------------------------------------
class AuditedWrites:
    """sys.addaudithook cannot be removed: the hook records only while a report runs."""
    active = False
    events = []
    WATCHED = {"os.remove", "os.rename", "os.mkdir", "os.rmdir", "os.chmod", "os.truncate", "os.symlink", "os.link", "os.utime",
               "subprocess.Popen", "os.system", "os.exec", "os.posix_spawn", "os.fork", "shutil.copyfile", "shutil.move",
               "shutil.rmtree", "tempfile.mkstemp", "tempfile.mkdtemp"}

    @classmethod
    def hook(cls, event, args):
        if not cls.active:
            return
        if event == "open":
            path, mode, flags = args
            writing = (mode is not None and any(c in str(mode) for c in "wax+")) or \
                (isinstance(flags, int) and flags & (os.O_WRONLY | os.O_RDWR | os.O_CREAT | os.O_TRUNC | os.O_APPEND))
            if writing:
                cls.events.append((event, args))
        elif event in cls.WATCHED:
            cls.events.append((event, args))


sys.addaudithook(AuditedWrites.hook)


class Claim4Report(unittest.TestCase):
    setUp = tr.ReportTest.setUp
    section = tr.ReportTest.section
    labels = tr.ReportTest.labels

    def report(self, *args):
        """pb26.py report in process, with an audit hook for any write or child process. Exceptions propagate."""
        out = io.StringIO()
        AuditedWrites.events.clear()
        AuditedWrites.active = True
        try:
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
                status = pb26.main(["report", *args, "--results", str(self.results)])
        finally:
            AuditedWrites.active = False
        self.assertEqual(AuditedWrites.events, [])
        return status, out.getvalue()

    def cli(self, *args):
        """pb26.py report as a script: (status, stdout, stderr). A traceback exits 1 too, so look at stderr."""
        done = subprocess.run([sys.executable, str(HERE / "pb26.py"), "report", *args, "--results", str(self.results)],
                              capture_output=True, text=True, timeout=60, env=clean_env())
        return done.returncode, done.stdout, done.stderr

    def runs(self, blocks=(4,), overrides=None):
        tr.write_runs(self.results, "p1", list(blocks), overrides)

    def edit(self, name, file, change):
        path = self.results / name / file
        data = json.loads(path.read_text())
        change(data)
        path.write_text(json.dumps(data))

    E03 = "p1-e03-2480-5580-rr-b4"
    E04 = "p1-e04-2400-rr-b4"

    def test_c4_report_is_read_only_and_starts_no_process_on_every_kind_of_run_set(self):
        self.runs((1, 4), {self.E03.replace("b4", "b1"): tr.invalid(), self.E04: {"summary": {"metrics": {}}}})
        (self.results / "p1-e03-2480-5580-lr-b4" / "summary.json").write_text("{bad")
        shutil.rmtree(self.results / "p1-e04-2400-lr-b4")
        before = tr.snapshot(self.results)
        status, text = self.report("p1", "--headline", "p1:1")
        self.assertEqual((status, tr.snapshot(self.results)), (1, before))
        self.assertIn("HEADLINE", text)

    def test_c4_a_read_only_results_folder_is_enough(self):
        self.runs()
        for path in [*self.results.rglob("*"), self.results]:
            path.chmod(0o555 if path.is_dir() else 0o444)
        self.addCleanup(lambda: [p.chmod(0o755) for p in [self.results, *self.results.rglob("*")] if p.is_dir()])
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (0, ""), out)

    def test_c4_malformed_or_missing_files_exit_1_without_a_traceback(self):
        contents = {"missing": None, "empty": "", "truncated": "{", "array": "[]", "null": "null", "string": '"x"', "number": "1",
                    "bad utf8": b"\xff\xfe{}", "directory": "DIR"}
        for name in (self.E03, self.E04):
            for file in ("checks.json", "env.json", "summary.json"):
                for kind, content in contents.items():
                    with self.subTest(run=name, file=file, kind=kind):
                        shutil.rmtree(self.results, ignore_errors=True)
                        self.runs()
                        path = self.results / name / file
                        path.unlink()
                        if content == "DIR":
                            path.mkdir()
                        elif isinstance(content, bytes):
                            path.write_bytes(content)
                        elif content is not None:
                            path.write_text(content)
                        status, out, err = self.cli("p1")
                        self.assertNotIn("Traceback", err)
                        self.assertEqual(err, "")
                        self.assertEqual(status, 1, out)
                        self.assertIn(f"{name}: {file}", self.section(out, "RECORDS\n"))

    def test_c4_a_file_that_cannot_be_read_is_a_record_problem(self):
        if os.geteuid() == 0:
            self.skipTest("root reads anything")
        self.runs()
        path = self.results / self.E04 / "env.json"
        path.chmod(0)
        self.addCleanup(path.chmod, 0o644)
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (1, ""), out)
        self.assertIn(f"{self.E04}: env.json cannot be read", out)

    def test_c4_step_metrics_absent_because_k6_crashed(self):
        for summary in ({}, {"metrics": {}}, {"metrics": []}, {"metrics": None}, {"metrics": {"http_reqs": {"count": 3}}},
                        {"metrics": {f"step_attempts{{step:{s}}}": 7 for s in ("low1", "high", "low2")}},  # not objects
                        {"metrics": {f"step_attempts{{step:{s}}}": {"count": "7"} for s in ("low1", "high", "low2")}}):  # not numbers
            with self.subTest(summary=summary):
                shutil.rmtree(self.results, ignore_errors=True)
                self.runs()
                (self.results / self.E03 / "summary.json").write_text(json.dumps(summary))
                status, out, err = self.cli("p1")
                self.assertEqual((status, err), (1, ""), out)
                records = self.section(out, "RECORDS\n")
                for step in ("low1", "high", "low2"):
                    self.assertIn(f"{self.E03}: summary.json has no step_attempts{{step:{step}}}", records)
                    self.assertIn(f"{self.E03} | valid | {step} | attempts n/a | successes n/a | failures n/a", out)

    def test_c4_a_run_with_only_some_e03_steps(self):
        metrics = {k: v for k, v in tr.REAL_STEPS.items() if "step:low2" not in k}
        self.runs((4,), {self.E03: {"summary": {"metrics": metrics}}})
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (1, ""), out)
        self.assertEqual(self.section(out, "RECORDS\n").splitlines(), [f"{self.E03}: summary.json has no step_attempts{{step:low2}}"])
        self.assertIn(f"{self.E03} | valid | high | attempts 598", out)
        self.assertIn(f"{self.E03} | valid | low2 | attempts n/a", out)

    def test_c4_attempts_above_plan_give_a_negative_share_and_zero_attempts_a_full_one(self):
        planned = pb26_report.planned_arrivals(2480, 5580)
        metrics = dict(tr.REAL_STEPS)
        metrics["step_attempts{step:low1}"] = {"count": 2 * planned["low1"]}
        metrics["step_attempts{step:high}"] = {"count": 0}
        for key in ("step_successes{step:high}", "step_success_duration{step:high}"):
            del metrics[key]
        metrics["step_attempts{step:low2}"] = {"count": planned["low2"]}  # exactly on plan
        metrics["step_successes{step:low2}"] = {"count": planned["low2"]}
        self.runs((4,), {self.E03: {"summary": {"metrics": metrics}}})
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (0, ""), out)
        rows = [line for line in out.splitlines() if line.startswith(self.E03 + " |")]
        self.assertTrue(rows[0].endswith("derived dropped share -100.00%"), rows[0])
        self.assertIn("attempts 0 | successes 0 | failures 0 | p50 n/a ms", rows[1])
        self.assertTrue(rows[1].endswith("derived dropped share +100.00%"), rows[1])
        self.assertTrue(rows[2].endswith("derived dropped share +0.00%"), rows[2])

    def test_c4_mixed_timestamp_forms_that_all_compare(self):
        """Python parses Z and offsets as aware times; the same form everywhere sorts, with or without fractions."""
        for stamps in (lambda i: f"2026-12-17T10:{i:02d}:00Z", lambda i: f"2026-12-17T10:{i:02d}:00+00:00",
                       lambda i: f"2026-12-17T10:{i:02d}:00", lambda i: f"2026-12-17T10:{i:02d}:00.5Z",
                       lambda i: f"2026-12-17T{11 + i // 60:02d}:{i % 60:02d}:00+01:00"):
            with self.subTest(sample=stamps(5)):
                shutil.rmtree(self.results, ignore_errors=True)
                self.runs((4,))
                for index, (name, _) in enumerate(pb26.plan("p1", [4])):
                    self.edit(name, "env.json", lambda data: data.update(started_at=stamps(index)))
                status, out, err = self.cli("p1")
                self.assertEqual((status, err), (0, ""), out)

    @unittest.expectedFailure
    def test_BROKEN_c4_naive_and_aware_timestamps_in_one_block_raise_a_type_error(self):
        """BROKEN: two env.json in one block, started_at '2026-12-17T10:05:00Z' (aware) and '2026-12-17T10:06:00' (naive).
        check_order sorts datetimes: TypeError: can't compare offset-naive and offset-aware datetimes, a traceback.
        The claim needs a record problem and exit 1."""
        self.runs((4,))
        self.edit(self.E04, "env.json", lambda data: data.update(started_at="2026-12-17T10:59:00"))
        status, out, err = self.cli("p1")
        self.assertEqual((status, "Traceback" in err), (1, False), err[-300:])

    def test_c4_a_prefix_given_twice_exits_1_without_a_traceback(self):
        self.runs()
        status, out, err = self.cli("p1", "p1")
        self.assertEqual((status, err), (1, ""), out)

    @unittest.expectedFailure
    def test_BROKEN_c4_a_prefix_given_twice_is_counted_twice_and_records_say_ok(self):
        """BROKEN (minor): `report p1 p1` reads every run twice. RECORDS says 'OK', COUNTS says 'p1 e03: 14/14 valid' and
        SETTINGS shows x28; the exit 1 comes only from ORDER ('two runs have the same started_at'). The claim needs the
        repeat refused or collapsed, with a RECORDS problem that names it."""
        self.runs()
        status, out, err = self.cli("p1", "p1")
        self.assertNotIn("14/14", out)
        self.assertNotIn("OK: every run has", self.section(out, "RECORDS\n"))

    def test_c4_e03_folder_without_its_high_rate_or_without_a_load_block(self):
        for change in (lambda d: d["load"].pop("high_rate_per_s"), lambda d: d.pop("load"), lambda d: d["load"].update(high_rate_per_s=None),
                       lambda d: d["load"].update(high_rate_per_s="5580"), lambda d: d["load"].update(rate_per_s=True)):
            with self.subTest():
                shutil.rmtree(self.results, ignore_errors=True)
                self.runs()
                self.edit(self.E03, "env.json", change)
                status, out, err = self.cli("p1")
                self.assertEqual((status, err), (1, ""), out)
                self.assertIn(f"{self.E03}: env.json has no rate_per_s and high_rate_per_s", self.section(out, "RECORDS\n"))
                self.assertIn(f"{self.E03} | valid | low1 | attempts 299", out)  # the counts still print

    @unittest.expectedFailure
    def test_BROKEN_c4_an_e04_run_that_recorded_a_spike_is_not_a_record_problem_of_the_report(self):
        """BROKEN (arguable; pb26.py run stops on it at run time, only the report does not): E04 env.json with
        load.high_rate_per_s 5580. The report prints 'high_rate_per_s: 2 distinct: 5580 x8, None x6', exits 0 and counts the
        run as valid. Nothing compares env.json with the plan (rate, high rate, seed, policy), so a spike E04 run, an E03
        run at another rate or a run of another policy than its name passes. A record check would exit 1."""
        self.runs()
        self.edit(self.E04, "env.json", lambda data: data["load"].update(high_rate_per_s=5580))
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (1, ""), out)

    @unittest.expectedFailure
    def test_BROKEN_c4_an_e03_run_recorded_at_another_rate_is_not_a_record_problem_of_the_report(self):
        """BROKEN (arguable, same cause): E03 env.json with rate_per_s 2400 and high_rate_per_s 9999. The derived dropped
        share silently uses those numbers; exit 0."""
        self.runs()
        self.edit(self.E03, "env.json", lambda data: data["load"].update(rate_per_s=2400, high_rate_per_s=9999))
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (1, ""), out)

    @unittest.expectedFailure
    def test_BROKEN_c4_a_zero_rate_in_env_json_divides_by_zero(self):
        """BROKEN: E03 env.json with load.rate_per_s 0 (also high_rate_per_s 0). planned_arrivals gives 0 planned
        arrivals for low1 and step_rows divides by it: ZeroDivisionError, a traceback instead of a record problem."""
        self.runs()
        self.edit(self.E03, "env.json", lambda data: data["load"].update(rate_per_s=0))
        status, out, err = self.cli("p1")
        self.assertEqual((status, "Traceback" in err), (1, False), err[-300:])

    @unittest.expectedFailure
    def test_BROKEN_c4_a_load_block_that_is_not_an_object_is_an_attribute_error(self):
        """BROKEN: env.json {"load": "x"} (also a list). step_rows guards with isinstance, but pb25_report.settings and the
        SETTINGS loop of pb26_report call (env.get('load') or {}).get(...): AttributeError: 'str' has no attribute 'get'."""
        self.runs()
        self.edit(self.E04, "env.json", lambda data: data.update(load="x"))
        status, out, err = self.cli("p1")
        self.assertEqual((status, "Traceback" in err), (1, False), err[-300:])

    @unittest.expectedFailure
    def test_BROKEN_c4_a_docker_block_that_is_not_an_object_is_an_attribute_error(self):
        """BROKEN: env.json {"docker": "x"}; settings() does (env.get('docker') or {}).get(k): AttributeError."""
        self.runs()
        self.edit(self.E04, "env.json", lambda data: data.update(docker="x"))
        status, out, err = self.cli("p1")
        self.assertEqual((status, "Traceback" in err), (1, False), err[-300:])

    @unittest.expectedFailure
    def test_BROKEN_c4_an_unhashable_setting_is_a_type_error(self):
        """BROKEN: env.json {"config_hash": ["a"]} (also git_commit, load.seed or load.high_rate_per_s as a list or object).
        settings() puts the value in a collections.Counter: TypeError: unhashable type: 'list'."""
        self.runs()
        self.edit(self.E04, "env.json", lambda data: data.update(config_hash=["a"]))
        status, out, err = self.cli("p1")
        self.assertEqual((status, "Traceback" in err), (1, False), err[-300:])

    @unittest.expectedFailure
    def test_BROKEN_c4_very_deeply_nested_json_is_a_recursion_error(self):
        """BROKEN (exotic): summary.json of 200000 '[' characters. json.loads raises RecursionError, which load() does not
        catch (it catches OSError and ValueError), so the report ends in a traceback instead of a record problem."""
        self.runs()
        (self.results / self.E03 / "summary.json").write_text("[" * 200000)
        status, out, err = self.cli("p1")
        self.assertEqual((status, "Traceback" in err), (1, False), err[-300:])

    @unittest.expectedFailure
    def test_BROKEN_c4_more_successes_than_attempts_is_not_a_record_problem(self):
        """BROKEN (arguable): step_successes{step:high} 700 with step_attempts{step:high} 598. The row prints
        'failures -102' and the report exits 0 and calls the run valid; the pair is impossible, so the record is corrupt."""
        metrics = dict(tr.REAL_STEPS, **{"step_successes{step:high}": {"count": 700}})
        self.runs((4,), {self.E03: {"summary": {"metrics": metrics}}})
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (1, ""), out)

    def test_c4_bad_headlines_and_odd_results_folders_exit_1_without_a_traceback(self):
        self.runs()
        for headline in ("p1", "p1:", "p1:1,", ":1", "p2:1", "p1:x", "p1:1;2", "p1:-1", "p1:99"):
            with self.subTest(headline=headline):
                status, out, err = self.cli("p1", "--headline", headline)
                self.assertNotIn("Traceback", err)
                self.assertEqual(status, 1, out)
        file = self.results / "afile"
        file.write_text("x")
        for target in (file, self.results / "missing"):
            done = subprocess.run([sys.executable, str(HERE / "pb26.py"), "report", "p1", "--results", str(target)], capture_output=True,
                                  text=True, timeout=60, env=clean_env())
            self.assertEqual((done.returncode, "Traceback" in done.stderr), (1, False), done.stderr)

    def test_c4_a_run_folder_that_is_a_file_or_a_dangling_link_is_missing_not_a_crash(self):
        self.runs()
        shutil.rmtree(self.results / self.E04)
        (self.results / self.E04).write_text("x")
        shutil.rmtree(self.results / "p1-e04-2400-lr-b4")
        (self.results / "p1-e04-2400-lr-b4").symlink_to(self.results / "nowhere")
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (1, ""), out)
        self.assertIn(f"{self.E04}: folder is missing", out)

    # --- labels -----------------------------------------------------------------------------------------------
    DROPPED = tr.DROPPED
    CPU = "generator CPU peak 170% exceeds 160%"

    def test_c4_label_rules_over_every_combination_of_cpu_and_reasons(self):
        reasons = {"none": [], "dropped": [self.DROPPED], "cpu": [self.CPU], "dropped+cpu": [self.DROPPED, self.CPU],
                   "dropped+other": [self.DROPPED, "worker failed"], "other": ["worker failed"], "cpu+other": [self.CPU, "x"],
                   "dropped-like": ["dropped share exceeds 1% (many dropped)"], "dropped twice": [self.DROPPED, self.DROPPED],
                   "dropped with newline": [self.DROPPED + "\n"], "number": [3], "none item": [None]}
        for peak, limit in itertools.product((None, 50, 160, 160.0000001, 170, "170", True, math.inf), (None, 160, "160", 0)):
            for kind, reason_list in reasons.items():
                with self.subTest(peak=peak, limit=limit, reasons=kind):
                    run = {"checks": {"run_valid": False, "generator_cpu_peak_pct": peak, "generator_cpu_limit_pct": limit},
                           "reasons": reason_list}
                    number = lambda v: v if isinstance(v, (int, float)) and not isinstance(v, bool) else None
                    over = number(peak) is not None and number(limit) is not None and number(peak) > number(limit)
                    texts = [str(r) for r in reason_list]
                    load = bool(texts) and all(re.fullmatch(r"dropped share exceeds 1% \(\d+ dropped, \d+ attempts\)|"
                                                            r"generator CPU peak \S+% exceeds \d+%", t) for t in texts)
                    expected = ("measurement invalid" if over else
                                "not sustained" if load and any(t.startswith("dropped share exceeds 1%") for t in texts) else "other")
                    if kind == "dropped-like":  # starts like a dropped reason, is no load reason: not every reason is one
                        expected = "measurement invalid" if over else "other"
                    self.assertEqual(pb26_report.label(run), expected)

    def test_c4_cpu_exactly_at_its_limit_is_not_a_measurement_problem(self):
        run = {"checks": {"generator_cpu_peak_pct": 160, "generator_cpu_limit_pct": 160}, "reasons": [self.DROPPED]}
        self.assertEqual(pb26_report.label(run), "not sustained")
        run["checks"]["generator_cpu_peak_pct"] = 160.01
        self.assertEqual(pb26_report.label(run), "measurement invalid")
        self.assertEqual(pb26_report.label(dict(run, reasons=[])), "measurement invalid")  # CPU alone is enough
        self.assertEqual(pb26_report.label({"checks": {"generator_cpu_peak_pct": 160, "generator_cpu_limit_pct": 160}, "reasons": []}), "other")

    def test_c4_testbed_limit_is_never_printed_for_any_rate_reason_or_rr_state(self):
        reasons = [[self.DROPPED], [self.CPU], [self.DROPPED, self.CPU], ["worker failed"], []]
        overrides = {}
        for index, (name, _) in enumerate(pb26.plan("p1", [1])):
            reason_list = reasons[index % len(reasons)]
            overrides[name] = {"checks": {"run_valid": False, "invalid_reasons": reason_list, "dropped_share": 0.05,
                                          "generator_cpu_peak_pct": 50 if index % 2 else 170},
                               "load": {"rate_per_s": 12400}}  # the rate that is a testbed limit for E02
        self.runs((1,), overrides)
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (0, ""), out)
        self.assertNotIn("testbed limit", out)
        self.assertEqual({line.split(": ")[1] for line in self.section(out, "LABELS\n").splitlines()},
                         {"measurement invalid", "not sustained", "other"})
        self.assertNotIn("testbed limit", Path(HERE / "pb26_report.py").read_text().replace("`testbed limit` does not exist", ""))

    def test_c4_every_invalid_run_gets_exactly_one_label_and_is_listed_once(self):
        overrides = {name: tr.invalid() for name, _ in pb26.plan("p1", [1])}
        self.runs((1,), overrides)
        status, out, err = self.cli("p1")
        self.assertEqual((status, err), (0, ""), out)
        self.assertEqual(len(self.section(out, "LABELS\n").splitlines()), 14)
        self.assertEqual(len(self.section(out, "INVALID\n").splitlines()), 14)
        self.assertIn("p1 e03: 0/7 valid", out)
        self.assertIn("labels: not sustained 7", out)

    def test_c4_run_valid_that_is_not_a_boolean_is_a_record_problem_and_counts_as_invalid(self):
        for value in ("true", 1, None, "false", [True]):
            with self.subTest(value=value):
                shutil.rmtree(self.results, ignore_errors=True)
                self.runs((4,), {self.E04: {"checks": {"run_valid": value}}})
                status, out, err = self.cli("p1")
                self.assertEqual((status, err), (1, ""), out)
                self.assertIn(f"{self.E04}: checks.json run_valid is not true or false", out)
                self.assertIn("p1 e04: 6/7 valid", out)

    def test_c4_in_process_report_matches_the_script_and_never_writes(self):
        self.runs((4,), {self.E03: tr.invalid()})
        status, text = self.report("p1")
        self.assertEqual(status, 0)
        self.assertEqual((0, text), self.cli("p1")[:2])


# ---------------------------------------------------------------------------------------------------------------
# Claim 5: pilot.js assigns a request to a step by the time it started.
# ---------------------------------------------------------------------------------------------------------------
STEP_LINE = re.compile(r"^\s*const step = (?P<expression>.+);$", re.M)


def js(value):
    return {None: "undefined", True: "true", False: "false"}.get(value) if value is None or isinstance(value, bool) else (
        "NaN" if isinstance(value, float) and math.isnan(value) else "Infinity" if value == math.inf else
        "-Infinity" if value == -math.inf else json.dumps(value))


def assign(cases):
    """Evaluate the step expression of pilot.js, copied from its source, for (scenario name, start time, now) cases in k6.
    `spike` is true; Date.now() and scenario.startTime are the case's values. Returns the step names or None."""
    expression = STEP_LINE.search(PILOT_JS.read_text())["expression"]
    rows = ",".join(f"[{js(name)},{js(start)},{js(now)}]" for name, start, now in cases)
    script = (f"const steps = ['low1', 'high', 'low2']; const spike = true;\nexport default function () {{\n  const out = [];\n"
              f"  for (const [name, startTime, now] of [{rows}]) {{\n    const scenario = {{ name, startTime }};\n"
              f"    const Date = {{ now: () => now }};\n    const step = {expression};\n"
              f"    out.push(step === undefined ? null : step);\n  }}\n  console.log('RESULT ' + JSON.stringify(out));\n}}\n")
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / "step.js"
        path.write_text(script)
        done = subprocess.run([K6, "run", "--quiet", "--vus", "1", "--iterations", "1", "--log-format=raw", str(path)], capture_output=True,
                              text=True, timeout=60, env=dict(os.environ, K6_NO_USAGE_REPORT="true"))
    marker = [line for line in (done.stdout + done.stderr).splitlines() if line.startswith("RESULT ")]
    assert marker, done.stderr
    return json.loads(marker[0][7:])


@unittest.skipUnless(K6, "k6 is required to evaluate the step expression")
class Claim5Steps(unittest.TestCase):
    START = 1_800_000_000_000  # scenario.startTime in ms

    def at(self, *offsets_ms, name="measure", start=None):
        start = self.START if start is None else start
        return assign([(name, start, start + offset if isinstance(offset, (int, float)) else offset) for offset in offsets_ms])

    def test_c5_boundary_requests_land_in_the_right_step(self):
        offsets = (0, 1, 59_899, 59_900, 59_999, 60_000, 60_001, 119_899, 119_900, 119_999, 120_000, 120_001, 179_900, 179_999)
        want = ["low1"] * 5 + ["high"] * 5 + ["low2"] * 4
        self.assertEqual(self.at(*offsets), want)

    def test_c5_after_180_seconds_it_is_in_low2_or_in_none(self):
        for found in self.at(180_000, 180_001, 200_000, 3_600_000):
            self.assertIn(found, ("low2", None))

    def test_c5_a_request_before_the_scenario_started_or_a_nan_start_is_in_no_step(self):
        before = self.at(-1, -59_999, -60_000, -60_001, -1_000_000)
        self.assertEqual(before, [None] * 5)
        for bad in (math.nan, None, math.inf, "x"):  # Date.now() - startTime is NaN or -Infinity: steps[...] is undefined
            with self.subTest(startTime=bad):
                self.assertEqual(assign([("measure", bad, self.START)]), [None])

    def test_c5_a_nan_or_undefined_clock_is_in_no_step(self):
        self.assertEqual(assign([("measure", self.START, math.nan), ("measure", self.START, None), ("measure", self.START, "x")]), [None] * 3)

    def test_c5_warmup_and_other_scenarios_are_never_in_a_step(self):
        for name in ("warmup", "Measure", "measure ", "", "measured", None):
            with self.subTest(name=name):
                self.assertEqual(self.at(0, 60_000, 120_000, name=name), [None] * 3)

    def test_c5_the_source_takes_the_step_before_the_request_and_counts_only_inside_if_step(self):
        text = PILOT_JS.read_text()
        self.assertLess(text.index("const step ="), text.index("http.get("))  # by the time it started, not when it ended
        self.assertEqual(text.count("Date.now()"), 1)
        block = text[text.index("if (step) {"):]
        self.assertLess(block.index("stepAttempts.add(1"), block.index("if (res.status === 200)"))
        self.assertGreater(block.index("stepSuccesses.add(1"), block.index("if (res.status === 200)"))
        self.assertGreater(block.index("stepSuccessDuration.add("), block.index("if (res.status === 200)"))
        self.assertEqual(block.count("res.status"), 1)  # only status 200 is a success: no <400 shortcut
        self.assertEqual(text.count("stepAttempts.add"), 1)

    def test_c5_without_high_rate_there_is_no_step_at_all(self):
        text = PILOT_JS.read_text()
        self.assertIn("const spike = Boolean(__ENV.HIGH_RATE);", text)
        self.assertFalse([name for name in k6_options()["thresholds"] if name.startswith("step_")])


@unittest.skipUnless(K6 and os.environ.get("PB26_SLOW") == "1", "set PB26_SLOW=1 for the 3-minute real k6 run")
class Claim5RealRun(unittest.TestCase):
    """One real run of pilot.js (RATE 4, HIGH_RATE 8, warm-up 2 s, 180 s) against a local stub that fails every 4th
    request, with the arrival time of every request noted by the stub. k6's per-step counts must match the stub's, the
    warm-up must be in no step, and failures must be attempts but not successes."""

    def test_c5_real_k6_counts_match_what_a_stub_server_saw(self):
        from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
        seen, lock = [], threading.Lock()

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                with lock:
                    seen.append(time.time())
                    status = 500 if len(seen) % 4 == 0 else 200
                    seen[-1] = (seen[-1], status)
                self.send_response(status)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"ok")

            def log_message(self, *args):
                pass

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        with tempfile.TemporaryDirectory() as directory:
            summary = Path(directory) / "summary.json"
            process = subprocess.Popen(
                [K6, "run", *k6_args(TARGET=f"http://127.0.0.1:{server.server_port}", RATE="4", HIGH_RATE="8", WARMUP="2s", VUS="20",
                                     MIN_SUCCESS="0"), "--log-format=raw", f"--summary-export={summary}", str(PILOT_JS)],
                stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True, env=dict(os.environ, K6_NO_USAGE_REPORT="true"))
            start = []
            for line in process.stderr:
                if line.strip() == "measure_start" and not start:
                    start.append(time.time())
            process.wait(timeout=400)
            process.stderr.close()
            metrics = json.loads(summary.read_text())["metrics"]
        self.assertTrue(start, "k6 never printed measure_start")
        zero = start[0]

        def count(name):
            value = metrics.get(name) or {}
            return value.get("count", value.get("values", {}).get("count", 0))

        by_step = {}
        for stamp, status in seen:
            offset = stamp - zero
            step = "low1" if 0 <= offset < 60 else "high" if 60 <= offset < 120 else "low2" if 120 <= offset < 180 else None
            if step:
                by_step.setdefault(step, []).append(status)
        warmup = [stamp for stamp, _ in seen if stamp < zero]
        self.assertGreaterEqual(len(warmup), 4)  # the warm-up did send requests
        total = 0
        for step in ("low1", "high", "low2"):
            attempts, successes = count(f"step_attempts{{step:{step}}}"), count(f"step_successes{{step:{step}}}")
            total += attempts
            with self.subTest(step=step):
                self.assertLessEqual(abs(attempts - len(by_step[step])), 4)  # clock offset of the measure_start line
                self.assertLess(successes, attempts)  # failures are attempts but not successes
                self.assertLessEqual(abs((attempts - successes) - sum(s != 200 for s in by_step[step])), 4)
        self.assertEqual(total, count("http_reqs{scenario:measure}"))  # no warm-up request is in a step, none is missing
        self.assertEqual(sum(count(f"step_successes{{step:{s}}}") for s in ("low1", "high", "low2")), count("measured_successful_requests"))


# ---------------------------------------------------------------------------------------------------------------
# Claim 6: PB-25 is unchanged.
# ---------------------------------------------------------------------------------------------------------------
class Claim6Pb25Unchanged(unittest.TestCase):
    DIGEST = "2217a42dfe6208cece98fc0d630fd9e8bdc5b357c20f404944846f92bbdc4d46"

    def dry_run(self, seed):
        return subprocess.check_output([sys.executable, str(HERE / "pb25.py"), "run", "demo", "--dry-run"], text=True,
                                       env=clean_env(PYTHONHASHSEED=seed))

    def test_c6_the_pb25_dry_run_digest_is_pinned_and_independent_of_the_hash_seed(self):
        output = self.dry_run("3")
        self.assertEqual(hashlib.sha256(output.encode()).hexdigest(), self.DIGEST)
        self.assertEqual(output, self.dry_run("random"))
        self.assertEqual(len(output.splitlines()), 98)
        self.assertNotIn("HIGH_RATE", output)

    def test_c6_using_pb26_in_the_same_process_does_not_change_the_pb25_plan(self):
        before = pb25.plan("demo")
        pb26.plan("demo")
        pb26.parse_args(["run", "demo", "--block", "1"])
        with contextlib.redirect_stdout(io.StringIO()):
            pb26.main(["run", "demo", "--dry-run"])
        self.assertEqual(pb25.plan("demo"), before)
        self.assertEqual((pb25.POLICIES, pb25.BLOCKS, pb25.RATES), (("rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay"), (1, 2, 3, 4, 5), (3100, 6200, 9300, 12400)))

    def test_c6_pb25_main_and_report_still_work_after_pb26_was_imported(self):
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()) as out:
            self.assertEqual(pb25.main(["report", "demo", "--results", directory]), 1)  # no run folders: a record problem
        self.assertIn("no run folders for prefix demo", out.getvalue())

    def test_c6_pilot_sh_without_high_rate_gives_k6_the_plain_constant_options(self):
        if not K6:
            self.skipTest("k6 is required")
        plain = k6_options()
        self.assertEqual(plain["scenarios"]["measure"]["executor"], "constant-arrival-rate")
        self.assertEqual(plain, k6_options(HIGH_RATE=""))
        self.assertFalse([name for name in plain["thresholds"] if name.startswith("step_")])


if __name__ == "__main__":
    unittest.main()
