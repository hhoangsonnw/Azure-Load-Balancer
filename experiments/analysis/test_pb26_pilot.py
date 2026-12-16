"""Tests of the E03 spike switch HIGH_RATE in experiments/pilot.sh and experiments/k6/pilot.js (PB-26; AC-28, NFR-01).

The full pilot.sh run with a stubbed Docker (command line and env.json, set and unset) is TestPilotScript in pilot_test.go.
"""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
BASE = {"RATE": "2480", "VUS": "200", "DURATION": "180s", "SCENARIO": "E03"}


class ValidationTests(unittest.TestCase):
    def pilot(self, **env):
        """pilot.sh with go and docker stubs that fail loudly: a validation that does not stop it would be seen."""
        with tempfile.TemporaryDirectory() as home:
            stubs = Path(home) / "stubs"
            stubs.mkdir()
            for name in ("go", "docker"):
                (stubs / name).write_text("#!/bin/sh\necho 'stub: pilot.sh got past its validation' >&2\nexit 99\n")
                (stubs / name).chmod(0o755)
            return subprocess.run(["/bin/bash", str(ROOT / "experiments/pilot.sh"), "x"], capture_output=True, text=True,
                                  env={"PATH": f"{stubs}:/usr/bin:/bin", "HOME": home, **BASE, **env}, timeout=60)

    def test_invalid_high_rates_exit_2_before_anything_starts(self):
        for env, message in (
                ({"HIGH_RATE": "abc"}, "HIGH_RATE must be a positive integer"),
                ({"HIGH_RATE": "0"}, "HIGH_RATE must be a positive integer"),
                ({"HIGH_RATE": "-5580"}, "HIGH_RATE must be a positive integer"),
                ({"HIGH_RATE": "55.8"}, "HIGH_RATE must be a positive integer"),
                ({"HIGH_RATE": "2480"}, "HIGH_RATE must be greater than RATE"),
                ({"HIGH_RATE": "2000"}, "HIGH_RATE must be greater than RATE"),
                ({"HIGH_RATE": "08000", "RATE": "9000"}, "HIGH_RATE must be greater than RATE"),  # leading zeros are not octal
                ({"HIGH_RATE": "5580", "SCENARIO": "E04"}, "HIGH_RATE is only for SCENARIO=E03"),
                ({"HIGH_RATE": "5580", "SCENARIO": "pilot"}, "HIGH_RATE is only for SCENARIO=E03"),
                ({"HIGH_RATE": "5580", "SCENARIO": "E03x"}, "HIGH_RATE is only for SCENARIO=E03"),
                ({"HIGH_RATE": "5580", "DURATION": "60s"}, "DURATION must be 180s when HIGH_RATE is set"),
                ({"HIGH_RATE": "5580", "DURATION": "0180s", "WARMUP": "29s"}, "WARMUP must be")):  # 0180s passes, the next check fails
            with self.subTest(env=env):
                done = self.pilot(**env)
                self.assertEqual(done.returncode, 2, done.stderr)
                self.assertIn(message, done.stderr)
                self.assertNotIn("stub:", done.stderr)

    def test_a_valid_or_empty_high_rate_is_not_a_validation_error(self):
        for high in ("5580", "05580", ""):
            with self.subTest(high=high):
                done = self.pilot(HIGH_RATE=high)
                self.assertNotIn("HIGH_RATE", done.stderr)
                self.assertIn("stub:", done.stderr)  # it reached the lab lock, where the stub stops it


@unittest.skipUnless(shutil.which("k6"), "k6 is required to inspect pilot.js")
class OptionsTests(unittest.TestCase):
    def options(self, **extra):
        env = {"TARGET": "http://proxy:8080", "MIX": "light", "SEED": "1", "RATE": "2480", "WARMUP": "30s",
               "DURATION": "180s", "VUS": "200", "MIN_SUCCESS": "10000", **extra}
        args = [item for key, value in env.items() for item in ("-e", f"{key}={value}")]
        return json.loads(subprocess.check_output(["k6", "inspect", *args, str(ROOT / "experiments/k6/pilot.js")],
                                                  text=True, env={**os.environ, "K6_NO_USAGE_REPORT": "true"}, timeout=60))

    def test_without_high_rate_measure_is_a_constant_arrival_rate_and_has_no_step_metrics(self):
        plain = self.options()
        measure = plain["scenarios"]["measure"]
        self.assertEqual((measure["executor"], measure["rate"], measure["duration"], measure["startTime"]),
                         ("constant-arrival-rate", 2480, "3m0s", "30s"))
        self.assertFalse([name for name in plain["thresholds"] if name.startswith("step_")])
        self.assertEqual(plain, self.options(HIGH_RATE=""))  # empty counts as unset

    def test_with_high_rate_measure_has_exactly_the_spike_stages(self):
        spiked = self.options(HIGH_RATE="5580")
        measure = spiked["scenarios"]["measure"]
        self.assertEqual((measure["executor"], measure["startRate"], measure["timeUnit"], measure["startTime"],
                          measure["preAllocatedVUs"]), ("ramping-arrival-rate", 2480, "1s", "30s", 200))
        self.assertEqual([(stage["duration"], stage["target"]) for stage in measure["stages"]],
                         [("1m0s", 2480), ("1s", 5580), ("59s", 5580), ("1s", 2480), ("59s", 2480)])
        self.assertEqual(spiked["scenarios"]["warmup"], self.options()["scenarios"]["warmup"])  # unchanged: constant, low rate
        for step in ("low1", "high", "low2"):
            for metric in ("step_attempts", "step_successes", "step_success_duration"):
                self.assertIn(f"{metric}{{step:{step}}}", spiked["thresholds"])
        rest = {key: value for key, value in spiked.items() if key not in ("scenarios", "thresholds")}
        self.assertEqual(rest, {key: value for key, value in self.options().items() if key not in ("scenarios", "thresholds")})


if __name__ == "__main__":
    unittest.main()
