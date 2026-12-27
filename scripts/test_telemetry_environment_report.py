"""Synthetic cross-site aggregate tests; no private organization data."""

import gzip
import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import telemetry_environment_report as report
from telemetry_environment_report import generate, read_scope
from telemetry_history import object_path

ORG = "11111111-1111-4111-8111-111111111111"
SOURCE = "22222222-2222-4222-8222-222222222222"
WINDOW = ("2026-11-10T00:00:00+00:00", "2026-12-10T00:00:00+00:00")


def scope(root, site, org=ORG, window=WINDOW):
    root.mkdir(parents=True, exist_ok=True)
    raw = json.dumps({"collector": {"name": "bridgectl", "version": "synthetic"},
        "events": [], "created_at": window[0]}).encode()
    checksum = hashlib.sha256(raw).hexdigest()
    key = f"{site}/{org}/{SOURCE}/batch/{checksum}.json.gz"
    path = object_path(root, key, org, site)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(gzip.compress(raw))
    (root / "ballast-telemetry-manifest.json").write_text(json.dumps({"organization_id": org,
        "prefix": f"{site}/{org}/", "scan": {"complete": True, "generation": 2},
        "objects": {key: {"key": key, "checksum": checksum, "size": path.stat().st_size}}}))
    quality = {"event_window_start": window[0], "event_window_end": window[1],
        "full_archive_cached": True, "objects_cached": 1, "manifest_generation": 2,
        "sessions_in_event_window": 1, "strict_window": {"events": 2,
            "event_types": {"question": 1, "answer": 1}},
        "completeness": {"complete": 1, "incomplete": 0, "open": 0, "unverified": 0}}
    (root / "quality.json").write_text(json.dumps(quality))
    (root / "analysis_complete.json").write_text(json.dumps({"status": "complete",
        "manifest_generation": 2, "window_start": window[0], "window_end": window[1]}))
    (root / "logical_question_quality.json").write_text(json.dumps({
        "event_window_start": window[0], "event_window_end": window[1],
        "manifest_generation": 2, "logical_questions_strict_window": 1,
        "duplicate_observations_strict_window": 0,
        "duplicate_observations_terminal_supported_strict_window": 0,
        "answered_strict_first_question_window": 1}))
    dataset = root / "datasets"
    dataset.mkdir(exist_ok=True)
    (dataset / "github_associations.jsonl").write_text("")
    (root / "github_quality.json").write_text(json.dumps({
        "manifest_generation": 2, "event_window_start": window[0],
        "event_window_end": window[1], "association_sha256": hashlib.sha256(b"").hexdigest(),
        "sessions": 1, "joins": {"exact_start_only": 1}, "text_scan_truncated": False}))
    (dataset / "sessions.jsonl").write_text(json.dumps({"providers": ["codex"],
        "capture_policy": ["question", "answer"], "include_redacted_text": True}) + "\n")


class EnvironmentReportTests(unittest.TestCase):
    def test_aggregates_separate_sites_and_rejects_window_or_scope_mismatch(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            prod = root / "production"
            dev = root / "development" / ORG
            scope(prod, "bridge.orchael.com")
            scope(dev, "bridge.orchael.dev")
            inventory = root / "development-organizations.json"
            inventory.write_text(json.dumps([ORG]))
            result = generate(prod, root / "development", inventory, root / "reports")
            self.assertEqual(result["production"]["objects"], 1)
            self.assertEqual(result["development"]["strict_events"], 2)
            self.assertEqual(result["combined"]["sessions"], 2)
            self.assertEqual(result["combined"]["collector_versions_by_object"], {"bridgectl synthetic": 2})
            self.assertEqual((root / "reports/environment-comparison.json").stat().st_mode & 0o777, 0o600)
            with patch.object(report, "decoded_object", side_effect=AssertionError("immutable metadata was rescanned")):
                self.assertEqual(generate(prod, root / "development", inventory, root / "reports")["combined"]["objects"], 2)
            with self.assertRaisesRegex(ValueError, "site scope"):
                read_scope(dev, "bridge.orchael.com")
            scope(dev, "bridge.orchael.dev", window=(WINDOW[0], "2026-12-11T00:00:00+00:00"))
            with self.assertRaisesRegex(ValueError, "windows differ"):
                generate(prod, root / "development", inventory, root / "reports")


if __name__ == "__main__":
    unittest.main()
