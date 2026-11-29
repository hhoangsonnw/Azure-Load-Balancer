import tempfile
import unittest
from decimal import Decimal
from pathlib import Path

from runs import Missing, read_runs


class ReadRunsTest(unittest.TestCase):
    def test_missing_tokens_and_measured_values(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory, "runs.csv")
            path.write_text(
                'run_id,attempts,dropped,p50_ms,p95_ms,invalid_reason\n'
                'first,10,0,0,unavailable,not_applicable\n'
                'second,unavailable,1,0.125,1.23456789,"code 99; stopped worker"\n',
                encoding="utf-8",
            )
            first, second = read_runs(path)
            self.assertEqual(first["dropped"], 0)
            self.assertEqual(first["p50_ms"], Decimal("0"))
            self.assertIs(first["p95_ms"], Missing.UNAVAILABLE)
            self.assertIs(first["invalid_reason"], Missing.NOT_APPLICABLE)
            self.assertIs(second["attempts"], Missing.UNAVAILABLE)
            self.assertEqual(second["p95_ms"], Decimal("1.23456789"))
            self.assertEqual(second["invalid_reason"], "code 99; stopped worker")

    def test_empty_and_missing_fields(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory, "runs.csv")
            for data in ("first,\n", "first\n", "first,0,extra\n"):
                with self.subTest(data=data):
                    path.write_text("run_id,dropped\n" + data, encoding="utf-8")
                    with self.assertRaisesRegex(ValueError, "line 2"):
                        read_runs(path)


if __name__ == "__main__":
    unittest.main()
