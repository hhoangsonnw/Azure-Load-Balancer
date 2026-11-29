"""Read pilot run records with distinct missing values."""

import csv
from decimal import Decimal
from enum import Enum


class Missing(Enum):
    UNAVAILABLE = "unavailable"
    NOT_APPLICABLE = "not_applicable"


def read_runs(path):
    """Return records as dictionaries, with numeric metrics and Missing values."""
    integers = {"offered_rps", "attempts", "successes", "dropped"}
    decimals = {
        "p50_ms", "p95_ms", "p99_ms", "cpu_sd", "fallback_rate",
        "credits_min", "detection_s", "repair_s", "cost_usd",
    }
    records = []
    with open(path, encoding="utf-8", newline="") as source:
        reader = csv.DictReader(source)
        if not reader.fieldnames or "" in reader.fieldnames:
            raise ValueError("missing CSV header field")
        for row in reader:
            if None in row or any(value in ("", None) for value in row.values()):
                raise ValueError(f"malformed row ending on line {reader.line_num}")
            for field, value in row.items():
                if value in ("unavailable", "not_applicable"):
                    row[field] = Missing(value)
                elif field in integers:
                    row[field] = int(value)
                elif field in decimals:
                    row[field] = Decimal(value)
            records.append(row)
    return records
