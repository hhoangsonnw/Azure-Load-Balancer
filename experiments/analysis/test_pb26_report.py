"""Tests of the read-only PB-26 report (AC-28, NFR-01, NFR-05)."""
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

import pb26
import pb26_report

DOCKER = {"ncpu": 8, "mem_total_bytes": 8322383872}
DROPPED = "dropped share exceeds 1% (3 dropped, 97 attempts)"  # as internal/runrecord/record.go writes it
# The step metrics of one real k6 run of pilot.js (RATE 5, HIGH_RATE 10, 180 s, local stub server, 1 request in 10 failed).
REAL_STEPS = {
    "step_attempts{step:low1}": {"count": 299}, "step_attempts{step:high}": {"count": 598}, "step_attempts{step:low2}": {"count": 303},
    "step_successes{step:low1}": {"count": 269}, "step_successes{step:high}": {"count": 538}, "step_successes{step:low2}": {"count": 273},
    "step_success_duration{step:low1}": {"p(50)": 0.958, "p(95)": 6.3218, "p(99)": 13.28884},
    "step_success_duration{step:high}": {"p(50)": 0.78, "p(95)": 5.1068, "p(99)": 9.10325},
    "step_success_duration{step:low2}": {"p(50)": 1.568, "p(95)": 9.2362, "p(99)": 11.47112},
}


def write_runs(results, prefix, blocks, overrides=None):
    """Synthetic run folders for the planned runs of `blocks`, started one minute apart in planned order.
    overrides: {name: {"checks": {...}, "env": {...}, "load": {...}, "summary": {...}}} merged over the valid defaults."""
    overrides = overrides or {}
    start = datetime(2026, 12, 17, 10, 0, tzinfo=timezone.utc)
    for index, (name, env) in enumerate(pb26.plan(prefix, blocks)):
        over = overrides.get(name, {})
        checks = {"run_valid": True, "invalid_reasons": [], "dropped_share": 0.0,
                  "generator_cpu_peak_pct": 50, "generator_cpu_limit_pct": 160}
        load = {"policy": env["POLICY"], "seed": 1, "rate_per_s": int(env["RATE"]), "vus": 200,
                "proxy_config": env["PROXY_CONFIG"]}
        if env["HIGH_RATE"]:
            load["high_rate_per_s"] = int(env["HIGH_RATE"])
        meta = {"name": name, "started_at": (start + timedelta(minutes=index)).strftime("%Y-%m-%dT%H:%M:%SZ"),
                "git_commit": "c1", "config_hash": "h1", "docker": DOCKER, "load": dict(load, **over.get("load", {}))}
        meta.update(over.get("env", {}))
        summary = {"metrics": dict(REAL_STEPS)} if env["SCENARIO"] == "E03" else {}
        summary.update(over.get("summary", {}))
        checks.update(over.get("checks", {}))
        folder = results / name
        folder.mkdir(parents=True)
        for file, data in (("checks.json", checks), ("env.json", meta), ("summary.json", summary)):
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
        """Run `pb26.py report` in process; return (status, stdout). Checks that nothing is written or started."""
        before = snapshot(self.results)
        out = io.StringIO()
        with patch.object(subprocess, "run", fail), patch.object(subprocess, "Popen", fail), \
                contextlib.redirect_stdout(out):
            status = pb26.main(["report", *args, "--results", str(self.results)])
        self.assertEqual(snapshot(self.results), before)
        return status, out.getvalue()

    def section(self, text, name):
        body = text.split(name, 1)[1]
        return "" if body.startswith("\n") else body.split("\n\n", 1)[0]

    def labels(self, text):
        return dict(line.split(": ") for line in self.section(text, "LABELS\n").splitlines())

    def test_clean_set_exits_0_with_counts_order_settings_and_no_invalid_runs(self):
        write_runs(self.results, "p1", [4])
        (self.results / "other-e03-2480-5580-rr-b4").mkdir()  # another prefix: ignored
        status, text = self.report("p1")
        self.assertEqual(status, 0, text)
        self.assertIn("p1 e03: 7/7 valid; ", text)
        self.assertIn("lrt-decay 1/1", text)
        self.assertIn("p1 e04: 7/7 valid", text)
        self.assertIn("p1 b4 E03+E04: OK", text)
        self.assertIn("p1 high_rate_per_s: 2 distinct: 5580 x7, None x7", text)
        self.assertIn("p1 seed: 1 distinct: 1 x14", text)
        self.assertEqual(self.section(text, "INVALID\n"), "")
        self.assertNotIn("HEADLINE", text)

    def test_the_step_table_of_an_e03_run_comes_from_the_real_k6_metrics(self):
        name = "p1-e03-2480-5580-rr-b4"
        write_runs(self.results, "p1", [4], {name: {"load": {"rate_per_s": 5, "high_rate_per_s": 10}}})
        status, text = self.report("p1")
        self.assertEqual(status, 0, text)
        rows = [line for line in self.section(text, "STEPS").splitlines() if line.startswith(name)]
        self.assertEqual(rows, [
            f"{name} | valid | low1 | attempts 299 | successes 269 | failures 30 | p50 0.96 ms | p95 6.32 ms | p99 13.29 ms"
            " | derived dropped share +0.33%",
            f"{name} | valid | high | attempts 598 | successes 538 | failures 60 | p50 0.78 ms | p95 5.11 ms | p99 9.10 ms"
            " | derived dropped share -0.08%",  # planned 7.5 + 59 * 10 = 597.5
            f"{name} | valid | low2 | attempts 303 | successes 273 | failures 30 | p50 1.57 ms | p95 9.24 ms | p99 11.47 ms"
            " | derived dropped share -0.17%"])  # planned 7.5 + 59 * 5 = 302.5
        self.assertEqual(sum(line.count(" | low1 | ") for line in text.splitlines()), 7)  # every E03 run, no E04 run
        self.assertNotIn("p1-e04-2400-rr-b4 | valid | low1", text)

    def test_planned_arrivals_integrate_the_stages_of_pilot_js(self):
        self.assertEqual(pb26_report.planned_arrivals(2480, 5580), {"low1": 148800, "high": 333250, "low2": 150350})
        self.assertEqual(sum(pb26_report.planned_arrivals(2480, 5580).values()), 632400)
        self.assertEqual(pb26_report.planned_arrivals(5, 10), {"low1": 300, "high": 597.5, "low2": 302.5})

    def test_a_step_with_every_request_failed_and_a_step_exactly_on_plan(self):
        name = "p1-e03-2480-5580-rr-b4"
        metrics = dict(REAL_STEPS, **{"step_attempts{step:low1}": {"count": 300}})  # planned 60 * 5 = 300
        for key in ("step_successes{step:low1}", "step_success_duration{step:low1}"):
            del metrics[key]  # k6 reports no count and no percentiles for a metric that never got a sample
        write_runs(self.results, "p1", [4], {name: {"load": {"rate_per_s": 5, "high_rate_per_s": 10}, "summary": {"metrics": metrics}}})
        status, text = self.report("p1")
        self.assertEqual(status, 0, text)
        self.assertIn(f"{name} | valid | low1 | attempts 300 | successes 0 | failures 300 | p50 n/a ms | p95 n/a ms | p99 n/a ms"
                      " | derived dropped share +0.00%", text)

    def test_an_e03_run_without_its_rates_has_no_derived_share_and_exits_1(self):
        name = "p1-e03-2480-5580-rr-b4"
        write_runs(self.results, "p1", [4])
        path = self.results / name / "env.json"
        meta = json.loads(path.read_text())
        del meta["load"]["high_rate_per_s"]
        path.write_text(json.dumps(meta))
        status, text = self.report("p1")
        self.assertEqual(status, 1)
        self.assertIn(f"{name}: env.json has no rate_per_s and high_rate_per_s", self.section(text, "RECORDS\n"))
        self.assertIn(f"{name} | valid | high | attempts 598 | successes 538 | failures 60 | p50 0.78 ms | p95 5.11 ms"
                      " | p99 9.10 ms | derived dropped share n/a", text)

    def test_a_dropping_step_shows_its_derived_share_and_an_invalid_run_stays_listed(self):
        name = "p1-e03-2480-5580-lr-b4"
        metrics = dict(REAL_STEPS, **{"step_attempts{step:high}": {"count": 300000}, "step_successes{step:high}": {"count": 290000}})
        del metrics["step_success_duration{step:high}"]  # no p-values: shown as n/a
        write_runs(self.results, "p1", [4], {name: dict(invalid(), summary={"metrics": metrics})})
        status, text = self.report("p1")
        self.assertEqual(status, 0, text)
        self.assertIn(f"{name} | INVALID | high | attempts 300000 | successes 290000 | failures 10000 | p50 n/a ms | p95 n/a ms"
                      " | p99 n/a ms | derived dropped share +9.98%", text)  # (333250 - 300000) / 333250
        self.assertIn(f"{name}: not sustained", text)

    def test_labels_and_testbed_limit_is_never_produced(self):
        reasons = {
            "p1-e03-2480-5580-rr-b1": invalid(generator_cpu_peak_pct=170),      # CPU above its limit
            "p1-e03-2480-5580-lr-b1": invalid(),                                # dropped share, a load reason
            "p1-e03-2480-5580-wrr-b1": invalid("worker failed", dropped_share=0.0),
            "p1-e04-2400-rr-b1": invalid(generator_cpu_peak_pct=170),           # rr invalid and overloaded: no rr rule here
            "p1-e04-2400-lr-b1": invalid(),                                     # rr valid, rr invalid: still not sustained
            "p1-e04-2400-lrt-b1": {"checks": {"run_valid": False, "invalid_reasons": [DROPPED, "lab check failed: x"]}},
            "p1-e04-2400-wrr-b1": invalid("generator CPU peak 85% exceeds 80%"),  # a CPU reason alone is no dropped share
        }
        write_runs(self.results, "p1", [1], reasons)
        status, text = self.report("p1")
        self.assertEqual(status, 0, text)
        self.assertEqual(self.labels(text), {
            "p1-e03-2480-5580-rr-b1": "measurement invalid", "p1-e03-2480-5580-lr-b1": "not sustained",
            "p1-e03-2480-5580-wrr-b1": "other", "p1-e04-2400-rr-b1": "measurement invalid",
            "p1-e04-2400-lr-b1": "not sustained", "p1-e04-2400-lrt-b1": "other", "p1-e04-2400-wrr-b1": "other"})
        self.assertNotIn("testbed limit", text)
        self.assertIn("p1 e04: 3/7 valid; ", text)
        self.assertIn("labels: measurement invalid 1, not sustained 1, other 2", text)
        self.assertIn("p1-e04-2400-wrr-b1 | other | dropped 3.00% | generator CPU peak 50% | generator CPU peak 85% exceeds 80%", text)

    def test_missing_folder_bad_file_stray_folder_and_a_missing_step_metric_exit_1(self):
        write_runs(self.results, "p1", [4])
        (self.results / "p1-e04-2400-lr-b4/checks.json").unlink()
        (self.results / "p1-e04-2400-p2c-b4/env.json").write_text("[1]")
        (self.results / "p1-e03-2480-5580-rr-b4/summary.json").write_text("{bad")
        shutil.rmtree(self.results / "p1-e04-2400-rr-b4")
        (self.results / "p1-garbage").mkdir()
        (self.results / "p1-e03-2480-5580-lr-b4/summary.json").write_text(json.dumps({"metrics": {}}))
        status, text = self.report("p1")
        self.assertEqual(status, 1)
        records = self.section(text, "RECORDS\n")
        for line in ("p1-e04-2400-lr-b4: checks.json is missing", "p1-e04-2400-p2c-b4: env.json is not a JSON object",
                     "p1-e03-2480-5580-rr-b4: summary.json cannot be read", "p1-garbage: name does not parse, ignored",
                     "p1-e04-2400-rr-b4: folder is missing",
                     "p1-e03-2480-5580-lr-b4: summary.json has no step_attempts{step:low1}"):
            self.assertIn(line, records)

    def test_e04_before_e03_or_a_swap_in_a_block_is_an_order_mismatch(self):
        write_runs(self.results, "p1", [1])
        e03, e04 = (self.results / f"p1-{part}-b1" for part in ("e03-2480-5580-rr", "e04-2400-rr"))
        stamps = [json.loads((folder / "env.json").read_text())["started_at"] for folder in (e03, e04)]
        for folder, stamp in ((e03, stamps[1]), (e04, stamps[0])):
            path = folder / "env.json"
            path.write_text(json.dumps(dict(json.loads(path.read_text()), started_at=stamp)))
        status, text = self.report("p1")
        self.assertEqual(status, 1)
        self.assertIn("p1 b1 E03+E04: MISMATCH", self.section(text, "ORDER\n"))

    def test_headline_counts_only_named_blocks_per_scenario(self):
        write_runs(self.results, "p1", [1, 2], {"p1-e03-2480-5580-rr-b1": invalid(), "p1-e04-2400-rr-b2": invalid()})
        status, text = self.report("p1", "--headline", "p1:1")
        self.assertEqual(status, 0, text)
        lines = self.section(text, "HEADLINE p1:1\n").splitlines()
        self.assertEqual(lines, ["e03: 6/7 valid; rr 0/1 wrr 1/1 lr 1/1 lrt 1/1 p2c 1/1 halb 1/1 lrt-decay 1/1",
                                 "e04: 7/7 valid; rr 1/1 wrr 1/1 lr 1/1 lrt 1/1 p2c 1/1 halb 1/1 lrt-decay 1/1"])

    def test_prefix_or_headline_block_without_run_folders_exits_1(self):
        write_runs(self.results, "p1", [4])
        status, text = self.report("p1", "p2")
        self.assertEqual(status, 1)
        self.assertIn("no run folders for prefix p2", self.section(text, "RECORDS\n"))
        status, text = self.report("p1", "--headline", "p1:5")
        self.assertEqual(status, 1)
        self.assertIn("headline block 5 of prefix p1 has no run folders", self.section(text, "RECORDS\n"))
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(pb26.main(["report", "p1", "--results", str(self.results / "nope")]), 1)

    def test_default_results_folder_and_no_lab_lock(self):
        write_runs(self.results / "results/raw", "p1", [4])
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(pb26.main(["report", "p1"], root=self.results), 0)
        # As a script: no lab lock and no guards, so it works while a campaign holds the lock.
        done = subprocess.run([sys.executable, pb26.__file__, "report", "p1", "--results", str(self.results / "results/raw")],
                              capture_output=True, text=True, env=dict(os.environ, PYTHONDONTWRITEBYTECODE="1"))
        self.assertEqual((done.returncode, "RECORDS" in done.stdout), (0, True), done.stderr)


if __name__ == "__main__":
    unittest.main()
