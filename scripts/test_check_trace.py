import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CHECKER = Path("scripts/check_trace.py")
DOCS = Path("docs/agent")
TRACE_HEADER = "| Source | Claim or question | AC | PB | Experiment | Evidence |"
DELIVERY_ROW = "| Delivery | Estimates reviewed after P1.1 | AC-12 | PB-12 | — | EV-42 |"


class TestCheckTrace(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        shutil.copytree(ROOT / DOCS, self.root / DOCS)
        (self.root / CHECKER.parent).mkdir()
        shutil.copyfile(ROOT / CHECKER, self.root / CHECKER)
        shutil.copyfile(ROOT / "CLAUDE.md", self.root / "CLAUDE.md")

    def run_checker(self):
        return subprocess.run(
            [sys.executable, CHECKER], cwd=self.root, capture_output=True, text=True
        )

    def assert_rejected(self, filename, old, new, expected):
        path = self.root / DOCS / filename
        text = path.read_text(encoding="utf-8")
        self.assertEqual(text.count(old), 1)
        path.write_text(text.replace(old, new), encoding="utf-8")
        result = self.run_checker()
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn(expected, result.stdout)

    def test_current_docs(self):
        result = self.run_checker()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertTrue(result.stdout.startswith("OK ("), result.stdout)

    def test_r1_unescaped_pipe_adds_a_cell(self):
        self.assert_rejected(
            "03_Acceptance_Criteria.md", r"\|TestWorkloadIgnoresRequestControls",
            "|TestWorkloadIgnoresRequestControls", "table row has 5 cells, expected 4",
        )

    def test_r1_checks_rows_without_outer_pipes(self):
        self.assert_rejected(
            "05_Traceability.md", "| Delivery | Estimates reviewed after P1.1 | AC-12 | PB-12 | — | EV-42 |",
            "Delivery | AC-12 | PB-12 | — | EV-42", "table row has 5 cells, expected 6",
        )

    def test_r2_requires_an_ac_in_trace(self):
        self.assert_rejected(
            "05_Traceability.md", "| AC-12 | PB-12 |", "| — | PB-12 |",
            "AC-12 is missing from 05_Traceability.md",
        )

    def test_r2_requires_a_nonretired_pb_in_trace(self):
        self.assert_rejected(
            "05_Traceability.md", "| AC-12 | PB-12 |", "| AC-12 | — |",
            "PB-12 is missing from 05_Traceability.md",
        )

    def test_r3_requires_numeric_actual(self):
        self.assert_rejected(
            "04_Product_Backlog.md", "| done | AC-01 | — | 0.5 |",
            "| done | AC-01 | — | unknown |", "PB-01: done item requires a numeric Actual",
        )

    def test_r3_requires_done_dependencies(self):
        self.assert_rejected(
            "04_Product_Backlog.md", "| done | AC-01 | — | 0.5 |",
            "| todo | AC-01 | — | 0.5 |", "PB-02: done item depends on PB-01, which is not done",
        )

    def test_r4_requires_evidence_for_done_pb(self):
        self.assert_rejected(
            "05_Traceability.md", "| PB-12 | — | EV-42 |", "| PB-12 | — | |",
            "missing Evidence for PB-12",
        )

    def test_blank_line_splits_table_and_leaves_orphan_id(self):
        self.assert_rejected(
            "04_Product_Backlog.md", "\n| PB-02 | EP-01", "\n\n| PB-02 | EP-01",
            "PB-02 row is outside a table",
        )

    def test_orphan_row_cannot_define_id(self):
        self.assert_rejected(
            "04_Product_Backlog.md", "\n| PB-02 | EP-01", "\n\n| PB-02 | EP-01",
            "reference to undefined PB-02",
        )

    def test_fenced_table_cannot_supply_coverage(self):
        self.assert_rejected(
            "05_Traceability.md", DELIVERY_ROW,
            f"````markdown\n{TRACE_HEADER}\n|---|---|---|---|---|---|\n```\n{DELIVERY_ROW}\n````",
            "PB-12 is missing from 05_Traceability.md",
        )

    def test_fenced_table_cannot_define_evidence(self):
        old = "| EV-42 | 2026"
        path = self.root / DOCS / "07_Evidence_Log.md"
        row = next(line for line in path.read_text(encoding="utf-8").splitlines() if line.startswith(old))
        self.assert_rejected(
            "07_Evidence_Log.md", row,
            f"~~~markdown\n| ID | Date | Type | Related | Entry | Source / command |\n"
            f"|---|---|---|---|---|---|\n{row}\n~~~\n",
            "reference to undefined EV-42",
        )

    def test_tbd_is_not_evidence(self):
        self.assert_rejected(
            "05_Traceability.md", DELIVERY_ROW, DELIVERY_ROW.replace("EV-42", "TBD"),
            "missing Evidence for PB-12",
        )

    def test_notes_do_not_fill_empty_evidence(self):
        header_with_notes = TRACE_HEADER + " Notes |"
        row_with_notes = DELIVERY_ROW.replace("EV-42", "") + " EV-42 |"
        self.assert_rejected(
            "05_Traceability.md", DELIVERY_ROW,
            f"\n{header_with_notes}\n|---|---|---|---|---|---|---|\n{row_with_notes}",
            "missing Evidence for PB-12",
        )

    def test_shared_row_requires_evidence_for_each_done_pb(self):
        self.assert_rejected(
            "05_Traceability.md", DELIVERY_ROW, DELIVERY_ROW.replace("PB-12", "PB-11, PB-12"),
            "missing Evidence for PB-11",
        )

    def test_depends_on_requires_two_digit_pb_ids(self):
        self.assert_rejected(
            "04_Product_Backlog.md", "| done | AC-02 | PB-01 |", "| done | AC-02 | PB-1 |",
            "PB-02: invalid Depends-on 'PB-1'",
        )

    def test_depends_on_rejects_prose_around_valid_id(self):
        self.assert_rejected(
            "04_Product_Backlog.md", "| done | AC-02 | PB-01 |", "| done | AC-02 | after PB-01 |",
            "PB-02: invalid Depends-on 'after PB-01'",
        )

    def test_actual_cannot_be_negative(self):
        self.assert_rejected(
            "04_Product_Backlog.md", "| done | AC-01 | — | 0.5 |",
            "| done | AC-01 | — | -0.5 |", "PB-01: done item requires a numeric Actual that is finite and non-negative",
        )

    def test_actual_must_be_finite(self):
        self.assert_rejected(
            "04_Product_Backlog.md", "| done | AC-01 | — | 0.5 |",
            "| done | AC-01 | — | 1e999 |", "PB-01: done item requires a numeric Actual that is finite and non-negative",
        )


if __name__ == "__main__":
    unittest.main()
