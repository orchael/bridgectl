"""Synthetic, non-destructive retention selection tests."""

import datetime as dt
import json
from pathlib import Path
import tempfile
import unittest

from telemetry_cache import eligible_runs


class CacheTests(unittest.TestCase):
    def test_only_old_complete_noncurrent_runs_are_eligible(self):
        with tempfile.TemporaryDirectory() as temp:
            base = Path(temp)
            current = base / "ballast-telemetry-current"
            old = base / "ballast-telemetry-old"
            interrupted = base / "ballast-telemetry-interrupted"
            unrelated = base / "other-data"
            for path in (current, old, interrupted, unrelated):
                path.mkdir()
            for path, complete, timestamp in ((current, True, "2026-01-01T00:00:00Z"),
                    (old, True, "2026-01-01T00:00:00Z"),
                    (interrupted, False, "2026-01-01T00:00:00Z"),
                    (unrelated, True, "2026-01-01T00:00:00Z")):
                (path / "ballast-telemetry-manifest.json").write_text(json.dumps({"scan": {
                    "complete": complete, "completed_at": timestamp, "generation": 1}}))
                (path / "analysis_complete.json").write_text(json.dumps({"status": "complete", "manifest_generation": 1}))
                (path / "quality.json").write_text(json.dumps({"full_archive_cached": True, "manifest_generation": 1}))
            matches = eligible_runs(base, 30, current, dt.datetime(2026, 12, 10, tzinfo=dt.timezone.utc))
            self.assertEqual(matches, [old])

    def test_nested_current_and_unfinished_runs_are_protected(self):
        with tempfile.TemporaryDirectory() as temp:
            base = Path(temp)
            ancestor = base / "ballast-telemetry-old"
            current = ancestor / "nested-current"
            current.mkdir(parents=True)
            another = base / "ballast-telemetry-interrupted"
            another.mkdir()
            for path in (ancestor, another):
                (path / "ballast-telemetry-manifest.json").write_text(json.dumps({"scan": {
                    "complete": True, "completed_at": "2026-01-01T00:00:00Z", "generation": 2}}))
                (path / "analysis_complete.json").write_text(json.dumps({"status": "complete", "manifest_generation": 1}))
                (path / "quality.json").write_text(json.dumps({"full_archive_cached": True, "manifest_generation": 1}))
            self.assertEqual(eligible_runs(base, 30, current, dt.datetime(2026, 12, 10, tzinfo=dt.timezone.utc)), [])


if __name__ == "__main__":
    unittest.main()
