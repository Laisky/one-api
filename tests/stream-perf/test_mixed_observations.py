"""Cross-check recorded mixed benchmark counts against the fixed workload."""

import csv
from pathlib import Path
import unittest

import mixed
from mixed_observations import LATENCY_METRICS, latency_sample_counts


class MixedObservationsTest(unittest.TestCase):
    def test_counts_include_measured_zero_and_ignore_unavailable_observations(self):
        rows = [
            {"total_ms": 1, "first_content_ms": 0, "max_content_gap_ms": 0},
            {"total_ms": 2, "first_content_ms": None, "max_content_gap_ms": None},
        ]
        self.assertEqual(
            latency_sample_counts(rows),
            {"total_ms": 2, "first_content_ms": 1, "max_content_gap_ms": 1},
        )

    def test_recorded_counts_match_five_run_schedule(self):
        path = Path(__file__).parent / "results" / "20261214-log-shaped" / "runs.csv"
        with path.open(newline="") as handle:
            recorded = list(csv.DictReader(handle))
        for workload, size, heavy, expected in (
            ("mix", 400, False, (2000, 240, 240)),
            ("heavy", 120, True, (600, 600, 600)),
        ):
            cases = mixed.scenario(size, heavy) * 5
            samples = [
                {
                    "case": case,
                    "total_ms": 1,
                    "first_content_ms": 1 if mixed.CASES[case][2] else None,
                    "max_content_gap_ms": 0 if mixed.CASES[case][2] else None,
                }
                for case in cases
            ]
            counts = latency_sample_counts(samples)
            self.assertEqual(counts, dict(zip(LATENCY_METRICS, expected)))
            for version in ("v1", "v2"):
                with self.subTest(workload=workload, version=version):
                    profile = f"{workload}-c4-{version}"
                    seen = set()
                    for row in recorded:
                        cohort, metric, percentile = row["cohort_metric"].split("/")
                        if row["profile"] != profile or metric not in LATENCY_METRICS:
                            continue
                        if cohort == "all":
                            seen.add((metric, percentile, int(row["pair"])))
                        cohort_samples = samples if cohort == "all" else [
                            sample for sample in samples if sample["case"] == cohort
                        ]
                        self.assertEqual(
                            int(row["samples_over_five_runs_per_version"]),
                            latency_sample_counts(cohort_samples)[metric],
                            f"{profile} {row['cohort_metric']} pair {row['pair']}",
                        )
                    self.assertEqual(seen, {
                        (metric, percentile, pair)
                        for metric, percentile in (
                            ("total_ms", "p0.5"), ("total_ms", "p0.95"),
                            ("first_content_ms", "p0.95"), ("max_content_gap_ms", "p0.95"),
                        )
                        for pair in range(1, 6)
                    })
