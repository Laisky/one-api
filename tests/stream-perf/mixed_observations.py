"""Count reported per-request latency observations in a mixed trial."""

LATENCY_METRICS = ("total_ms", "first_content_ms", "max_content_gap_ms")


def latency_sample_counts(rows):
    """Count available observations, including measured zero durations."""
    counts = dict.fromkeys(LATENCY_METRICS, 0)
    for row in rows:
        for metric in LATENCY_METRICS:
            if row[metric] is not None:
                counts[metric] += 1
    return counts
