import contextlib
from datetime import datetime, timedelta, timezone
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import pb25

DOCKER = {"ncpu": 8, "mem_total_bytes": 8322383872}
DROPPED = "dropped share exceeds 1% (3 dropped, 97 attempts)"  # as internal/runrecord/record.go writes it


def write_runs(results, prefix, blocks, overrides=None):
    """Synthetic run folders for the planned runs of `blocks`, started one minute apart in planned order.
    overrides: {name: {"checks": {...}, "env": {...}}} merged over the valid defaults."""
    overrides = overrides or {}
    start = datetime(2026, 12, 10, 10, 0, tzinfo=timezone.utc)
    for index, (name, env) in enumerate(pb25.plan(prefix, blocks)):
        checks = {"run_valid": True, "invalid_reasons": [], "dropped_share": 0.0,
                  "generator_cpu_peak_pct": 50, "generator_cpu_limit_pct": 70}
        meta = {"name": name, "started_at": (start + timedelta(minutes=index)).strftime("%Y-%m-%dT%H:%M:%SZ"),
                "git_commit": "c1", "config_hash": "h1", "docker": DOCKER,
                "load": {"policy": env["POLICY"], "seed": 1, "rate_per_s": int(env["RATE"]), "vus": 200,
                         "proxy_config": env["PROXY_CONFIG"]}}
        checks.update(overrides.get(name, {}).get("checks", {}))
        meta.update(overrides.get(name, {}).get("env", {}))
        folder = results / name
        folder.mkdir(parents=True)
        for file, data in (("checks.json", checks), ("env.json", meta), ("summary.json", {})):
            (folder / file).write_text(json.dumps(data))


def invalid(reason=DROPPED, **checks):
    return {"checks": dict({"run_valid": False, "invalid_reasons": [reason], "dropped_share": 0.03}, **checks)}


def snapshot(root):
    return sorted((str(p.relative_to(root)), p.stat().st_mtime_ns, p.stat().st_size) for p in root.rglob("*"))


def fail(*args, **kwargs):
    raise AssertionError("the report started a process")


class ReportTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.results = Path(tmp.name)

    def report(self, *args):
        """Run `pb25.py report` in process; return (status, stdout). Checks that nothing is written or started."""
        before = snapshot(self.results)
        out = io.StringIO()
        with patch.object(subprocess, "run", fail), patch.object(subprocess, "Popen", fail), \
                contextlib.redirect_stdout(out):
            status = pb25.main(["report", *args, "--results", str(self.results)])
        self.assertEqual(snapshot(self.results), before)
        return status, out.getvalue()

    def section(self, text, name):
        return text.split(name + "\n", 1)[1].split("\n\n", 1)[0]

    def test_clean_set_exits_0_and_hyphenated_policy_parses(self):
        write_runs(self.results, "p1", [4])
        (self.results / "other-e01-6200-rr-b4").mkdir()  # another prefix: ignored
        (self.results / "p1-e01-6200-rr-b4.driver.log").write_text("x")  # a file: ignored
        status, text = self.report("p1")
        self.assertEqual(status, 0, text)
        self.assertIn("p1 e01 6200: 7/7 valid", text)
        self.assertIn("lrt-decay 1/1", text)
        self.assertIn("p1 git_commit: 1 distinct: c1 x7", text)
        self.assertIn("p1 (vus, rate_per_s): 1 distinct: (200, 6200) x7", text)
        self.assertEqual(self.section(text, "INVALID"), "")
        self.assertNotIn("HEADLINE", text)

    def test_every_label_rule_once_and_invalid_runs_keep_exit_0(self):
        rr12, rr9 = "p1-e02-12400-rr-b1", "p1-e02-9300-rr-b1"
        write_runs(self.results, "p1", [1], {
            rr12: invalid(), rr9: invalid(),
            "p1-e02-12400-wrr-b1": invalid(generator_cpu_peak_pct=90),  # a beats b: rr is invalid too
            "p1-e02-12400-lr-b1": invalid(),                            # b
            "p1-e02-9300-p2c-b1": invalid(),                            # c: rr invalid at another rate
            "p1-e02-3100-lrt-b1": invalid(),                            # d: rr valid
            "p1-e02-3100-halb-b1": invalid("worker failed", dropped_share=0.0),  # e
        })
        status, text = self.report("p1")
        self.assertEqual(status, 0, text)
        labels = dict(line.split(": ") for line in self.section(text, "LABELS").splitlines())
        self.assertEqual(labels, {
            rr12: "testbed limit", rr9: "measurement invalid",
            "p1-e02-12400-wrr-b1": "measurement invalid", "p1-e02-12400-lr-b1": "testbed limit",
            "p1-e02-9300-p2c-b1": "measurement invalid", "p1-e02-3100-lrt-b1": "not sustained",
            "p1-e02-3100-halb-b1": "other"})
        self.assertIn("p1-e02-3100-halb-b1 | other | dropped 0.00% | generator CPU peak 50% | worker failed", text)
        self.assertIn("p1-e02-12400-wrr-b1 | measurement invalid | dropped 3.00% | generator CPU peak 90%", text)
        self.assertIn("p1 e02 12400: 4/7 valid", text)
        self.assertIn("labels: measurement invalid 1, testbed limit 2", text)

    def test_missing_rr_is_measurement_invalid(self):
        write_runs(self.results, "p1", [4], {"p1-e01-6200-lr-b4": invalid()})
        shutil.rmtree(self.results / "p1-e01-6200-rr-b4")
        status, text = self.report("p1")
        self.assertEqual(status, 1)
        self.assertIn("p1-e01-6200-rr-b4: folder is missing", text)
        self.assertIn("p1-e01-6200-lr-b4: measurement invalid", text)

    def test_missing_or_bad_file_and_stray_folder_exit_1(self):
        write_runs(self.results, "p1", [4])
        (self.results / "p1-e01-6200-lr-b4/checks.json").unlink()
        (self.results / "p1-e01-6200-p2c-b4/env.json").write_text("[1]")
        (self.results / "p1-e01-6200-rr-b4/summary.json").write_text("{bad")
        (self.results / "p1-garbage").mkdir()
        status, text = self.report("p1")
        self.assertEqual(status, 1)
        records = self.section(text, "RECORDS")
        for line in ("p1-e01-6200-lr-b4: checks.json is missing", "p1-e01-6200-p2c-b4: env.json is not a JSON object",
                     "p1-e01-6200-rr-b4: summary.json cannot be read", "p1-garbage: name does not parse, ignored"):
            self.assertIn(line, records)

    def test_order_swap_exits_1_and_other_groups_stay_ok(self):
        write_runs(self.results, "p1", [1])
        names = [name for name, _ in pb25.plan("p1", [1]) if "-e02-9300-" in name]
        first, second = (json.loads((self.results / n / "env.json").read_text())["started_at"] for n in names[:2])
        for name, stamp in ((names[0], second), (names[1], first)):
            path = self.results / name / "env.json"
            path.write_text(json.dumps(dict(json.loads(path.read_text()), started_at=stamp)))
        status, text = self.report("p1")
        order = self.section(text, "ORDER")
        self.assertEqual(status, 1)
        self.assertIn("p1 b1 9300: MISMATCH", order)
        self.assertIn(f"planned {' '.join(names)}", order)
        self.assertIn(f"actual  {names[1]} {names[0]} {' '.join(names[2:])}", order)
        self.assertIn("p1 b1 3100: OK", order)

    def test_headline_counts_only_named_blocks_and_never_mixes_prefixes(self):
        write_runs(self.results, "p1", [1, 2], {"p1-e01-6200-rr-b1": invalid(), "p1-e01-6200-rr-b2": invalid()})
        write_runs(self.results, "p2", [4, 5], {"p2-e01-6200-lr-b4": invalid(), "p2-e01-6200-lr-b5": invalid()})
        status, text = self.report("p1", "p2", "--headline", "p1:1", "--headline", "p2:5")
        self.assertEqual(status, 0, text)
        head = self.section(text, "HEADLINE p1:1 p2:5")
        # p1 b1 (28 runs) + p2 b5 (7 runs); p1 b2 and p2 b4 are not counted although their rr and lr runs are invalid.
        self.assertIn("rate 6200: rr 1/2 wrr 2/2 lr 1/2 lrt 2/2 p2c 2/2 halb 2/2 lrt-decay 2/2", head)
        self.assertIn("3100 7/7 6200 12/14 9300 7/7 12400 7/7", head)
        self.assertEqual(len(self.section(text, "INVALID").splitlines()), 4)  # the listing keeps every invalid run
        self.assertIn("p2-e01-6200-lr-b4 |", text)

    def test_headline_has_one_line_per_rate_in_policy_order_over_selected_blocks_only(self):
        write_runs(self.results, "p1", [1, 2], {"p1-e01-6200-rr-b1": invalid(), "p1-e02-9300-lr-b2": invalid()})
        write_runs(self.results, "p2", [1, 4], {"p2-e01-6200-rr-b4": invalid(), "p2-e02-9300-rr-b1": invalid()})
        status, text = self.report("p1", "p2", "--headline", "p1:1", "--headline", "p2:4")
        self.assertEqual(status, 0, text)
        lines = self.section(text, "HEADLINE p1:1 p2:4").splitlines()
        self.assertEqual(lines[1:], [  # p1 b1 at four rates, p2 b4 at 6200 only; p1 b2 and p2 b1 never count
            "rate 3100: rr 1/1 wrr 1/1 lr 1/1 lrt 1/1 p2c 1/1 halb 1/1 lrt-decay 1/1",
            "rate 6200: rr 0/2 wrr 2/2 lr 2/2 lrt 2/2 p2c 2/2 halb 2/2 lrt-decay 2/2",
            "rate 9300: rr 1/1 wrr 1/1 lr 1/1 lrt 1/1 p2c 1/1 halb 1/1 lrt-decay 1/1",
            "rate 12400: rr 1/1 wrr 1/1 lr 1/1 lrt 1/1 p2c 1/1 halb 1/1 lrt-decay 1/1"])

    def test_prefix_or_headline_block_without_run_folders_exits_1(self):
        write_runs(self.results, "p1", [4])
        status, text = self.report("p1", "p2")
        self.assertEqual(status, 1)
        self.assertIn("no run folders for prefix p2", self.section(text, "RECORDS"))
        status, text = self.report("p1", "--headline", "p1:5")
        self.assertEqual(status, 1)
        self.assertIn("headline block 5 of prefix p1 has no run folders", self.section(text, "RECORDS"))
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(pb25.main(["report", "p1", "--results", str(self.results / "nope")]), 1)

    def test_equal_started_at_in_a_group_is_a_mismatch(self):
        write_runs(self.results, "p1", [1])
        names = [name for name, _ in pb25.plan("p1", [1]) if "-e02-9300-" in name]
        path = self.results / names[1] / "env.json"
        stamp = json.loads((self.results / names[0] / "env.json").read_text())["started_at"]
        path.write_text(json.dumps(dict(json.loads(path.read_text()), started_at=stamp)))
        status, text = self.report("p1")
        self.assertEqual(status, 1)
        self.assertIn("p1 b1 9300: MISMATCH", self.section(text, "ORDER"))

    def test_testbed_limit_needs_rr_not_overloaded_and_only_load_reasons(self):
        rr = "p1-e02-12400-rr-b1"
        write_runs(self.results, "p1", [1], {
            rr: invalid(generator_cpu_peak_pct=90),  # rr itself overloaded: the others are not a testbed limit
            "p1-e02-12400-lr-b1": invalid(),
            "p1-e02-9300-rr-b1": invalid(), "p1-e02-9300-lr-b1": invalid(),
            "p1-e02-3100-rr-b1": invalid(), "p1-e02-3100-lr-b1": invalid(),
            "p1-e02-6200-rr-b1": invalid(), "p1-e02-6200-lr-b1": invalid(),
        })
        _, text = self.report("p1")
        labels = dict(line.split(": ") for line in self.section(text, "LABELS").splitlines())
        self.assertEqual(labels[rr], "measurement invalid")
        self.assertEqual(labels["p1-e02-12400-lr-b1"], "measurement invalid")

    def test_other_reasons_never_give_testbed_limit_or_not_sustained(self):
        mixed = [DROPPED, "lab check failed: worker down"]
        write_runs(self.results, "p1", [1], {
            "p1-e02-12400-rr-b1": invalid(), "p1-e02-12400-lr-b1": invalid("lab check failed: x"),
            "p1-e02-3100-lr-b1": {"checks": {"run_valid": False, "invalid_reasons": mixed}},
            "p1-e02-3100-wrr-b1": invalid("generator CPU peak 85% exceeds 80%"),  # a CPU reason alone still counts
        })
        _, text = self.report("p1")
        labels = dict(line.split(": ") for line in self.section(text, "LABELS").splitlines())
        self.assertEqual(labels["p1-e02-12400-lr-b1"], "measurement invalid")
        self.assertEqual(labels["p1-e02-3100-lr-b1"], "measurement invalid")
        self.assertEqual(labels["p1-e02-12400-rr-b1"], "testbed limit")
        self.assertEqual(labels["p1-e02-3100-wrr-b1"], "other")  # a CPU reason alone is no dropped share

    def test_headline_needs_a_given_prefix(self):
        write_runs(self.results, "p1", [4])
        status, _ = self.report("p1", "--headline", "p9:1")
        self.assertEqual(status, 1)

    def test_default_results_folder_and_no_lab_lock(self):
        write_runs(self.results / "results/raw", "p1", [4])
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            status = pb25.main(["report", "p1"], root=self.results)
        self.assertEqual(status, 0)
        # As a script: no lab lock and no guards, so it works while a campaign holds the lock.
        done = subprocess.run([sys.executable, pb25.__file__, "report", "p1", "--results", str(self.results / "results/raw")],
                              capture_output=True, text=True, env=dict(os.environ, PYTHONDONTWRITEBYTECODE="1"))
        self.assertEqual((done.returncode, "RECORDS" in done.stdout), (0, True), done.stderr)


if __name__ == "__main__":
    unittest.main()
