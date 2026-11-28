import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CHECKER = Path("scripts/check_trace.py")
DOCS = Path("docs/agent")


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


if __name__ == "__main__":
    unittest.main()
