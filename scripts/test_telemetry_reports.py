"""Synthetic sparse-window report tests; no private telemetry is committed."""

import json
import hashlib
import os
from pathlib import Path
import tempfile
import unittest

from telemetry_reports import render, session_key


class ReportTests(unittest.TestCase):
    def test_session_key_includes_organization(self):
        one = {"organization_id": "org-a", "source_id": "source", "session_id": "session"}
        two = {**one, "organization_id": "org-b"}
        self.assertNotEqual(session_key(one), session_key(two))

    def test_empty_window_and_review_scores_render_without_invented_counts(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            quality = {"event_window_start": "2026-12-01T00:00:00+00:00",
                "event_window_end": "2026-12-02T00:00:00+00:00", "full_archive_cached": True,
                "objects_listed": 0, "objects_cached": 0, "completeness": {},
                "events_normalized": 0, "manifest_generation": 3,
                "strict_window": {"events": 0, "event_types": {}}}
            (root / "quality.json").write_text(json.dumps(quality))
            quality_timing = (root / "quality.json").stat()
            (root / "interaction_report.json").write_text("{}")
            provenance = {key: quality[key] for key in
                ("manifest_generation", "event_window_start", "event_window_end")}
            (root / "go_analysis_quality.json").write_text(json.dumps({**provenance,
                "report_sha256": hashlib.sha256(b"{}").hexdigest()}))
            (root / "logical_question_quality.json").write_text(json.dumps({**provenance,
                "analyzer_version": "synthetic-v1"}))
            github_provenance = {**provenance, "association_sha256": hashlib.sha256(b"").hexdigest()}
            (root / "github_quality.json").write_text(json.dumps(github_provenance))
            (root / "github_outcomes.json").write_text(json.dumps(github_provenance))
            dataset = root / "datasets"
            dataset.mkdir()
            for name in ("objects", "sessions", "github_associations", "logical_questions",
                    "questions", "answers", "session_context", "command_observations"):
                (dataset / f"{name}.jsonl").write_text("")
            (dataset / "logical_interaction_turns.jsonl").write_text(
                json.dumps({"direction": "agent", "chunk_index": 0}) + "\n" +
                json.dumps({"direction": "agent", "chunk_index": 1}) + "\n")
            (root / "ballast-telemetry-manifest.json").write_text(json.dumps({"scan": {
                "complete": True, "generation": 3}}))
            review = root / "classifier-review"
            review.mkdir()
            (review / "items.jsonl").write_text("")
            review_provenance = {**provenance, "analyzer_version": "synthetic-v1",
                "sample_version": "classifier-review-v2", "sample_id": hashlib.sha256(b"").hexdigest()}
            (review / "summary.json").write_text(json.dumps({**review_provenance,
                "status": "PENDING_HUMAN_REVIEW", "sample_items": 2}))
            scores = {**review_provenance, "status": "HUMAN_REVIEW_COMPLETE",
                "reviewed_items": 2, "question_precision": 0.5, "denominators": {"question": 2},
                "caveat": "synthetic stratified sample"}
            (review / "scores.json").write_text(json.dumps(scores))
            render(root)
            report_path = root / "reports/ballast-telemetry-quality-report.md"
            report = report_path.read_text()
            self.assertIn("0 questions; 0 answers", report)
            self.assertIn("HUMAN_REVIEW_COMPLETE", report)
            baseline = (root / "reports/ballast-effectiveness-baseline.md").read_text()
            self.assertIn("{'agent': 1} reconstructed interaction turns", baseline)
            question_base = {"organization_id": "org", "source_id": "source", "session_id": "session",
                "occurred_at": "2026-12-01T00:00:00Z", "text": "Synthetic?", "fingerprint": None}
            (dataset / "questions.jsonl").write_text(
                json.dumps({**question_base, "class": None}) + "\n" +
                json.dumps({**question_base, "class": "permission"}) + "\n")
            render(root)
            self.assertIn("'unknown': 1", (root / "reports/ballast-agent-interaction-analysis.md").read_text())
            (dataset / "questions.jsonl").write_text("")
            render(root)
            marker = json.loads((root / "analysis_complete.json").read_text())
            self.assertEqual(marker["manifest_generation"], 3)
            (review / "scores.json").write_text(json.dumps({**scores, "sample_id": "mismatch"}))
            render(root)
            self.assertIn("scores belong to a different sample", report_path.read_text())
            (dataset / "github_associations.jsonl").write_text('{"unexpected":"partial"}\n')
            with self.assertRaisesRegex(ValueError, "association dataset"):
                render(root)
            (dataset / "github_associations.jsonl").write_text("")
            (review / "scores.json").write_text(json.dumps(scores))
            logical_path = root / "logical_question_quality.json"
            original = logical_path.read_text()
            timing = logical_path.stat()
            mismatched = json.loads(original)
            mismatched["event_window_end"] = "2026-12-03T00:00:00+00:00"
            logical_path.write_text(json.dumps(mismatched))
            os.utime(logical_path, ns=(timing.st_atime_ns, timing.st_mtime_ns))
            with self.assertRaisesRegex(ValueError, "provenance"):
                render(root)
            logical_path.write_text(original)
            os.utime(logical_path, ns=(timing.st_atime_ns, timing.st_mtime_ns))
            render(root)
            (root / "quality.json").write_text(json.dumps(quality))
            with self.assertRaisesRegex(ValueError, "stale"):
                render(root)
            self.assertFalse((root / "analysis_complete.json").exists())
            (root / "quality.json").write_text(json.dumps(quality))
            os.utime(root / "quality.json", ns=(quality_timing.st_atime_ns, quality_timing.st_mtime_ns))
            (dataset / "answers.jsonl").unlink()
            with self.assertRaisesRegex(ValueError, "dataset is missing"):
                render(root)


if __name__ == "__main__":
    unittest.main()
