"""Tests of the read-only PB-27 report (AC-29, NFR-01, NFR-28)."""
import contextlib
from datetime import datetime, timedelta, timezone
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import pb27
import pb27_report

DOCKER = {"ncpu": 8, "mem_total_bytes": 8322383872}
DROPPED = "dropped share exceeds 1% (3 dropped, 97 attempts)"  # as internal/runrecord/record.go writes it
EVENTS = [{"event": "run_start"}, {"event": "run_end"}]


def write_runs(results, prefix, blocks, off_blocks=(), p95=None, rate=None, overrides=None):
    """Synthetic run folders for the planned runs, started one minute apart in planned order.
    p95: {policy: ms} (default HALB 80, Least Requests 100, the rest 120); rate: {policy: successes per 1,000 attempts};
    overrides: {name: {"checks": {...}, "events": [...] or None, "summary": {...}}}."""
    p95 = {"halb": 80, "lr": 100, **(p95 or {})}
    rate = rate or {}
    overrides = overrides or {}
    start = datetime(2026, 12, 17, 10, 0, tzinfo=timezone.utc)
    planned = pb27.plan(prefix, blocks) + pb27.plan(prefix, off_blocks, passive_off=True)
    for index, (name, env) in enumerate(planned):
        over, policy = overrides.get(name, {}), env["POLICY"]
        value = p95.get(policy + ("-off" if "-off-" in name else ""), 120)
        checks = {"run_valid": True, "invalid_reasons": [], "dropped_share": 0.0, "generator_cpu_peak_pct": 50,
                  "generator_cpu_limit_pct": 160,
                  "class_latency": {cls: {"p95_ms": value * scale} for cls, scale in (("cpu", 1), ("io", 0.5), ("light", 0.1))}}
        checks.update(over.get("checks", {}))
        meta = {"name": name, "started_at": (start + timedelta(minutes=index)).strftime("%Y-%m-%dT%H:%M:%SZ"),
                "git_commit": "c1", "config_hash": "h1", "docker": DOCKER,
                "load": {"policy": policy, "seed": 1, "rate_per_s": 2940, "vus": 200, "weak": "a", "mix": "e04",
                         "duration": "60s", "proxy_config": env["PROXY_CONFIG"]}}
        successes = rate.get(policy, 1000)
        summary = {"metrics": {"measured_success_duration": {"p(95)": value},
                               "http_reqs{scenario:measure}": {"count": 1000},
                               "measured_successful_requests": {"count": successes}}}
        summary.update(over.get("summary", {}))
        folder = results / name
        folder.mkdir(parents=True)
        for file, data in (("checks.json", checks), ("env.json", meta), ("summary.json", summary)):
            (folder / file).write_text(json.dumps(data))
        events = over.get("events", EVENTS)
        if events is not None:
            (folder / "events.jsonl").write_text("".join(json.dumps(event) + "\n" for event in events))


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

    def report(self, *prefixes):
        out = io.StringIO()
        with contextlib.redirect_stdout(out), patch.object(subprocess, "Popen", fail), patch.object(subprocess, "run", fail):
            status = pb27_report.report(prefixes or ("demo",), pb27.plan, self.results)
        return status, out.getvalue()

    def test_clean_campaign_reports_every_section_and_the_paired_median(self):
        write_runs(self.results, "demo", range(1, 6))
        before = snapshot(self.results)
        status, text = self.report()
        self.assertEqual(status, 0, text)
        self.assertEqual(snapshot(self.results), before)  # read-only
        self.assertIn("OK: every run has checks.json, env.json, summary.json and events.jsonl", text)
        self.assertIn("demo e05: 35/35 valid", text)
        self.assertIn("demo weak: 1 distinct: a x35", text)
        self.assertIn("H1 passive health ON (primary): 5 valid pairs", text)
        self.assertIn("median paired P95 diff -20.00% (n 5, range -20.00 to -20.00); median success diff +0.000 pp", text)
        self.assertIn("per class median P95 diff: cpu -20.00%, io -20.00%, light -20.00%", text)
        self.assertIn("criteria: n >= 5: yes; median P95 diff <= -10%: yes; median success diff within 0.5 pp: yes", text)
        self.assertIn("ejections in HALB or Least Requests primary runs: 0 run(s): matched passive-off runs are not required", text)
        self.assertNotIn("passive health OFF", text)
        self.assertIn("LIMITS: one concurrent capacity 29", text)

    def test_criteria_report_a_miss_and_a_success_gap(self):
        write_runs(self.results, "demo", range(1, 6), p95={"halb": 95}, rate={"halb": 990})
        status, text = self.report()
        self.assertEqual(status, 0)
        self.assertIn("median paired P95 diff -5.00%", text)
        self.assertIn("success diff -1.000 pp", text)
        self.assertIn("median P95 diff <= -10%: NO; median success diff within 0.5 pp: NO", text)

    def test_fewer_than_five_pairs_and_an_invalid_partner_drop_the_pair(self):
        write_runs(self.results, "demo", range(1, 6), overrides={"demo-e05-2940-lr-b3": invalid()})
        status, text = self.report()
        self.assertEqual(status, 0)
        self.assertIn("H1 passive health ON (primary): 4 valid pairs", text)
        self.assertNotIn("demo b3:", text)
        self.assertIn("n >= 5: NO", text)
        self.assertIn("demo-e05-2940-lr-b3: not sustained", text)
        self.assertIn("demo e05: 34/35 valid", text)

    def test_an_ejection_in_halb_requires_the_matched_runs_and_one_elsewhere_does_not(self):
        ejected = {"events": EVENTS + [{"event": "ejected", "backend": "worker1"}, {"event": "ejection_blocked"}]}
        write_runs(self.results, "demo", [1], overrides={"demo-e05-2940-rr-b1": ejected})
        status, text = self.report()
        self.assertIn("demo-e05-2940-rr-b1 | valid | ejected 1 | ejection_blocked 1", text)
        self.assertIn("ejections in HALB or Least Requests primary runs: 0 run(s)", text)
        self.assertIn("ejections in the other policies' runs: 1 run(s)", text)
        self.results = Path(tempfile.mkdtemp())
        self.addCleanup(subprocess.call, ["rm", "-rf", str(self.results)])
        write_runs(self.results, "demo", [1], overrides={"demo-e05-2940-halb-b1": ejected})
        status, text = self.report()
        self.assertIn("ejections in HALB or Least Requests primary runs: 1 run(s): matched passive-off runs are required", text)
        self.assertIn("ejections in the other policies' runs: 0 run(s)", text)

    def test_missing_or_broken_events_file_is_a_record_problem_for_every_run(self):
        write_runs(self.results, "demo", [1], overrides={
            "demo-e05-2940-rr-b1": {"events": None}, "demo-e05-2940-lr-b1": {"events": [{"event": "run_start"}]}})
        (self.results / "demo-e05-2940-halb-b1/events.jsonl").write_text("not json\n")
        status, text = self.report()
        self.assertEqual(status, 1)
        self.assertIn("demo-e05-2940-rr-b1: events.jsonl is missing", text)
        self.assertIn("demo-e05-2940-lr-b1: events.jsonl has no run_end event", text)
        self.assertIn("demo-e05-2940-halb-b1: events.jsonl line 1 is not an event", text)

    def test_matched_passive_off_runs_get_their_own_table_and_only_when_present(self):
        write_runs(self.results, "demo", range(1, 6), off_blocks=[1, 2], p95={"halb-off": 90, "lr-off": 100})
        status, text = self.report()
        self.assertEqual(status, 0, text)
        self.assertIn("H1 passive health OFF (matched runs): 2 valid pairs", text)
        self.assertIn("median paired P95 diff -10.00% (n 2", text)
        self.assertIn("criteria: median P95 diff <= -10%: yes", text)
        self.assertIn("H1 passive health ON (primary): 5 valid pairs", text)
        self.assertNotIn("is missing", text)

    def test_a_missing_run_folder_and_a_bad_order_stop_with_status_1(self):
        write_runs(self.results, "demo", [1])
        subprocess.check_call(["rm", "-rf", str(self.results / "demo-e05-2940-p2c-b1")])
        status, text = self.report()
        self.assertEqual(status, 1)
        self.assertIn("demo-e05-2940-p2c-b1: folder is missing", text)
        env = json.loads((self.results / "demo-e05-2940-rr-b1/env.json").read_text())
        env["started_at"] = "2026-12-17T09:00:00Z"
        (self.results / "demo-e05-2940-rr-b1/env.json").write_text(json.dumps(env))
        self.assertEqual(self.report()[0], 1)
        self.assertIn("MISMATCH", self.report()[1])

    def test_a_prefix_given_twice_is_refused(self):
        write_runs(self.results, "demo", [1])
        with self.assertRaisesRegex(ValueError, "given twice"):
            self.report("demo", "demo")
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            self.assertEqual(pb27.main(["report", "demo", "demo", "--results", str(self.results)]), 1)
        self.assertIn("pb27: a prefix is given twice", err.getvalue())

    def test_main_reports_through_the_plan_of_the_driver(self):
        write_runs(self.results, "demo", [1])
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            status = pb27.main(["report", "demo", "--results", str(self.results)])
        self.assertEqual(status, 0, out.getvalue())
        self.assertIn("H1 passive health ON (primary): 1 valid pairs", out.getvalue())


if __name__ == "__main__":
    unittest.main()
