"""Synthetic weekly orchestration tests for site-scoped discovery and stages."""

import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import telemetry_weekly as weekly

ORG_A = "11111111-1111-4111-8111-111111111111"
ORG_B = "22222222-2222-4222-8222-222222222222"


class WeeklyTests(unittest.TestCase):
    def test_development_discovery_paginates_only_site_prefix(self):
        pages = [
            {"CommonPrefixes": [{"Prefix": f"bridge.orchael.dev/{ORG_A}/"}],
                "IsTruncated": True, "NextContinuationToken": "next"},
            {"CommonPrefixes": [{"Prefix": f"bridge.orchael.dev/{ORG_B}/"}],
                "IsTruncated": False},
        ]
        with patch.object(weekly, "aws_json", side_effect=pages) as aws:
            self.assertEqual(weekly.discover_development_organizations("marka"), [ORG_A, ORG_B])
        self.assertEqual(aws.call_count, 2)
        self.assertIn("bridge.orchael.dev/", aws.call_args_list[0].args)
        self.assertIn("--continuation-token", aws.call_args_list[1].args)
        with patch.object(weekly, "aws_json", return_value={"CommonPrefixes": [
                {"Prefix": f"bridge.orchael.com/{ORG_A}/"}], "IsTruncated": False}):
            with self.assertRaisesRegex(ValueError, "unexpected development"):
                weekly.discover_development_organizations("marka")

    def test_scope_runs_incremental_stages_in_order_without_raw_output(self):
        with tempfile.TemporaryDirectory() as temp:
            calls = []
            def stage(name, args, env=None):
                calls.append((name, args))
                return {}
            with patch.object(weekly, "run_stage", side_effect=stage):
                weekly.run_scope(Path(temp), "bridge.orchael.dev", ORG_A, "marka",
                    "2026-11-10T00:00:00Z", "2026-12-10T00:00:00Z", None, 2, 3)
            self.assertEqual([name for name, _ in calls], [
                "telemetry_history.py", "telemetry_questions.py", "telemetry_evaluation.py",
                "telemetry_github.py", "telemetry_github_outcomes.py", "telemetry_reports.py"])
            self.assertIn("--all-objects", calls[0][1])
            self.assertIn("bridge.orchael.dev", calls[0][1])
            self.assertEqual(json.dumps(calls).count(ORG_A), 1)

    def test_stage_accepts_weekly_metadata_lines_and_drops_process_token(self):
        def fake_run(_command, **kwargs):
            self.assertNotIn("GITHUB_TOKEN", kwargs["env"])
            return SimpleNamespace(returncode=0, stdout='{"listing":true}\n{"quality":true}\n', stderr="")
        with patch.object(weekly.subprocess, "run", side_effect=fake_run):
            with patch.dict(weekly.os.environ, {"GITHUB_TOKEN": "synthetic"}):
                self.assertEqual(weekly.run_stage("telemetry_history.py", ["weekly"]), {"quality": True})


if __name__ == "__main__":
    unittest.main()
