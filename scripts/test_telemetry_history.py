"""Deterministic tests for the read-only historical telemetry pipeline."""

import contextlib
import base64
import datetime as dt
import gzip
import hashlib
import io
import json
import sqlite3
from pathlib import Path
import tempfile
import unittest
import zlib
from types import SimpleNamespace
from unittest.mock import patch

import telemetry_history as h

ORG = "11111111-1111-4111-8111-111111111111"
SOURCE = "22222222-2222-4222-8222-222222222222"


def make_object(root, events, segment="batch-test", site=h.SITE):
    raw = json.dumps({"created_at": "2026-12-01T00:00:00Z", "collector": {"name": "bridgectl", "version": "1"}, "events": events}, separators=(",", ":")).encode()
    digest = hashlib.sha256(raw).hexdigest()
    key = f"{site}/{ORG}/{SOURCE}/{segment}/{digest}.json.gz"
    path = h.object_path(root, key, ORG, site)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(gzip.compress(raw))
    return key, {"key": key, "size": path.stat().st_size, "source_id": SOURCE, "segment_id": segment,
                 "checksum": digest, "last_modified": "2026-12-01T00:00:01Z", "etag": "abc"}


def event(eid, seq, kind="question", text="Continue?"):
    return {"event_id": eid, "schema_version": 2, "occurred_at": "2026-12-01T00:00:00Z",
            "session_id": "session-1", "provider": "codex", "event_type": kind,
            "payload": {"sequence": seq, "text": text}}


class HistoryTests(unittest.TestCase):
    def test_site_scopes_are_isolated_and_development_paginates(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            dev = "bridge.orchael.dev"
            key, item = make_object(root, [event("dev-one", 1)], site=dev)
            pages = [
                {"Contents": [{"Key": key, "Size": item["size"],
                    "LastModified": item["last_modified"], "ETag": '"abc"'}],
                    "IsTruncated": True, "NextContinuationToken": "cursor-dev"},
                {"Contents": [], "IsTruncated": False},
            ]
            calls = []
            def fake(_profile, *args):
                calls.append(args)
                return pages[len(calls) - 1]
            with patch.object(h, "aws_json", side_effect=fake):
                first = h.sync_manifest(root, ORG, "marka", max_pages=1, site=dev)
                self.assertFalse(first["scan"]["complete"])
                second = h.sync_manifest(root, ORG, "marka", site=dev)
            self.assertEqual(second["prefix"], f"{dev}/{ORG}/")
            self.assertIn("--continuation-token", calls[1])
            db, counts = h.build_index(second, root, ORG)
            self.assertEqual(counts["events"], 1)
            db.close()
            db, repeat = h.build_index(second, root, ORG)
            self.assertEqual(repeat["new_objects"], 0)
            db.close()
            next_key, next_item = make_object(root, [event("dev-two", 2)], "batch-next", site=dev)
            second["objects"][next_key] = next_item
            db, incremental = h.build_index(second, root, ORG)
            self.assertEqual(incremental["new_objects"], 1)
            self.assertEqual(incremental["events"], 2)
            db.close()
            with self.assertRaisesRegex(ValueError, "scope differs"):
                h.load_manifest(root / "ballast-telemetry-manifest.json", ORG, h.SITE)
            with self.assertRaisesRegex(ValueError, "outside authorized"):
                h.object_path(root, key, ORG, h.SITE)
            with self.assertRaisesRegex(ValueError, "outside authorized"):
                h.object_path(root, key, "00000000-0000-0000-0000-000000000000", dev)

    def test_manifest_pages_resume_and_reject_cross_org_key(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            key, item = make_object(root, [event("one", 1)])
            pages = [
                {"Contents": [{"Key": key, "Size": item["size"], "LastModified": item["last_modified"], "ETag": '"abc"'}],
                 "IsTruncated": True, "NextContinuationToken": "cursor-1"},
                {"Contents": [], "IsTruncated": False},
            ]
            calls = []
            def fake(_profile, *args):
                calls.append(args)
                return pages[len(calls) - 1]
            with patch.object(h, "aws_json", side_effect=fake):
                first = h.sync_manifest(root, ORG, "marka", max_pages=1)
                self.assertFalse(first["scan"]["complete"])
                self.assertEqual(first["scan"]["continuation_token"], "cursor-1")
                second = h.sync_manifest(root, ORG, "marka")
            self.assertTrue(second["scan"]["complete"])
            self.assertIn("--continuation-token", calls[1])
            self.assertEqual(len(second["objects"]), 1)
            with self.assertRaises(ValueError):
                h.object_identity(key.replace(ORG, "00000000-0000-0000-0000-000000000000"), ORG)

    def test_resumes_partial_gzip_download_and_verifies_checksum(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            key, item = make_object(root, [event("one", 1)])
            final = h.object_path(root, key, ORG)
            data = final.read_bytes()
            final.unlink()
            half = len(data) // 2
            final.with_name(final.name + ".part").write_bytes(data[:half])
            def fake(_profile, *args):
                self.assertIn(f"bytes={half}-", args)
                Path(args[-1]).write_bytes(data[half:])
                return {}
            with patch.object(h, "aws_json", side_effect=fake):
                self.assertTrue(h.download_object(root, ORG, "marka", item))
            self.assertEqual(final.read_bytes(), data)
            final.write_bytes(data[:-1] + b"x")
            with self.assertRaises(Exception):
                h.decoded_object(final, item["checksum"])

    def test_complete_incremental_listing_prunes_expired_keys(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            key, item = make_object(root, [event("one", 1)])
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {key: item}
            h.atomic_json(root / "ballast-telemetry-manifest.json", manifest)
            with patch.object(h, "aws_json", return_value={"Contents": [], "IsTruncated": False}):
                refreshed = h.sync_manifest(root, ORG, "marka")
            self.assertTrue(refreshed["scan"]["complete"])
            self.assertEqual(refreshed["objects"], {})

    def test_deduplicates_events_and_marks_missing_sequence(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            k1, i1 = make_object(root, [event("one", 1), event("three", 3)], "batch-a")
            k2, i2 = make_object(root, [event("one", 1)], "batch-b")
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {k1: i1, k2: i2}
            db, counts = h.build_index(manifest, root, ORG)
            self.assertEqual(counts["events"], 2)
            self.assertEqual(counts["duplicates"], 1)
            rows = [json.loads(zlib.decompress(row[0])) for row in db.execute("SELECT event_json FROM events")]
            status, gaps, _, _ = h.summarize_session(rows, True)
            self.assertEqual(status, "incomplete")
            self.assertEqual(gaps, 1)
            db.close()

    def test_incremental_index_adds_only_new_immutable_object(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            k1, i1 = make_object(root, [event("one", 1)], "batch-a")
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {k1: i1}
            db, first = h.build_index(manifest, root, ORG)
            self.assertEqual(first["new_objects"], 1)
            db.close()
            k2, i2 = make_object(root, [event("two", 2)], "batch-b")
            manifest["objects"][k2] = i2
            db, second = h.build_index(manifest, root, ORG)
            self.assertEqual(second["new_objects"], 1)
            self.assertEqual(second["new_events"], 1)
            self.assertEqual(second["events"], 2)
            db.close()
            db, third = h.build_index(manifest, root, ORG)
            self.assertEqual(third["new_objects"], 0)
            self.assertEqual(third["events"], 2)
            db.close()

    def test_legacy_index_without_object_inventory_rejects_equal_count_replacement(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            old_key, old_item = make_object(root, [event("old", 1)], "batch-old")
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {old_key: old_item}
            db, _ = h.build_index(manifest, root, ORG)
            db.execute("DELETE FROM indexed_objects")
            db.commit()
            db.close()
            new_key, new_item = make_object(root, [event("new", 2)], "batch-new")
            manifest["objects"] = {new_key: new_item}
            with self.assertRaisesRegex(ValueError, "no object inventory"):
                h.build_index(manifest, root, ORG)

    def test_missing_object_remains_unindexed_and_unverified(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            key, item = make_object(root, [event("one", 1)])
            h.object_path(root, key, ORG).unlink()
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {key: item}
            db, counts = h.build_index(manifest, root, ORG)
            self.assertEqual(counts["new_objects"], 0)
            self.assertEqual(counts["events"], 0)
            self.assertEqual(counts["retained_cached_objects"], 0)
            self.assertEqual(db.execute("SELECT COUNT(*) FROM indexed_objects").fetchone()[0], 0)
            db.close()

    def test_fragment_rescan_preserves_malformed_source_defect(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            malformed = event("bad", 1)
            del malformed["session_id"]
            first_key, first_item = make_object(root, [malformed], "batch-a")
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {first_key: first_item}
            db, _ = h.build_index(manifest, root, ORG)
            db.close()
            fragment = event("fragment", 2, "telemetry_fragment")
            fragment["payload"]["fragment"] = {"sha256": "a" * 64, "index": 0,
                "count": 2, "encoding": "base64-json", "data": base64.b64encode(b"partial").decode()}
            key, item = make_object(root, [fragment], "batch-b")
            manifest["objects"][key] = item
            missing_key, missing_item = make_object(root, [event("missing", 3)], "batch-c")
            h.object_path(root, missing_key, ORG).unlink()
            manifest["objects"][missing_key] = missing_item
            db, _ = h.build_index(manifest, root, ORG)
            defect = db.execute("SELECT malformed_events,broken_fragments FROM source_defects WHERE source_id=?", (SOURCE,)).fetchone()
            self.assertEqual(defect, (1, 1))
            db.close()

    def test_late_fragment_joins_retained_indexed_object_after_manifest_expiry(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            original = event("joined", 1)
            raw = json.dumps(original, separators=(",", ":")).encode()
            digest = hashlib.sha256(raw).hexdigest()
            middle = len(raw) // 2
            def fragment(index, data):
                value = event(f"part-{index}", index + 2, "telemetry_fragment")
                value["payload"]["fragment"] = {"sha256": digest, "index": index,
                    "count": 2, "encoding": "base64-json", "data": base64.b64encode(data).decode()}
                return value
            old_key, old_item = make_object(root, [fragment(0, raw[:middle])], "batch-old")
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {old_key: old_item}
            db, first = h.build_index(manifest, root, ORG)
            self.assertEqual(first["broken_fragments"], 1)
            db.close()
            new_key, new_item = make_object(root, [fragment(1, raw[middle:])], "batch-new")
            manifest["objects"] = {new_key: new_item}
            db, second = h.build_index(manifest, root, ORG)
            self.assertEqual(second["retained_cached_objects"], 1)
            self.assertEqual(second["broken_fragments"], 0)
            self.assertEqual(db.execute("SELECT COUNT(*) FROM events WHERE event_id='joined'").fetchone()[0], 1)
            db.close()
            unrelated = event("unrelated-part", 4, "telemetry_fragment")
            unrelated["payload"]["fragment"] = {"sha256": "b" * 64, "index": 0,
                "count": 2, "encoding": "base64-json", "data": base64.b64encode(b"partial").decode()}
            third_key, third_item = make_object(root, [unrelated], "batch-third")
            manifest["objects"][third_key] = third_item
            db, third = h.build_index(manifest, root, ORG)
            self.assertEqual(third.get("duplicates", 0), second.get("duplicates", 0))
            self.assertEqual(third.get("conflicts", 0), second.get("conflicts", 0))
            self.assertEqual(db.execute("SELECT COUNT(*) FROM fragment_observations").fetchone()[0], 1)
            db.close()

    def test_session_boundaries_parse_fractional_timestamps(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            early = event("early", 1, "session_started")
            early["occurred_at"] = "2026-12-01T00:00:00Z"
            late = event("late", 2, "session_ended")
            late["occurred_at"] = "2026-12-01T00:00:00.1Z"
            key, item = make_object(root, [late, early])
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {key: item}
            db, _ = h.build_index(manifest, root, ORG)
            h.export_datasets(manifest, db, root, ORG,
                dt.datetime.fromisoformat("2026-12-01T00:00:00+00:00"),
                dt.datetime.fromisoformat("2026-12-01T00:00:01+00:00"))
            session = json.loads((root / "datasets/sessions.jsonl").read_text().splitlines()[0])
            self.assertEqual(session["first_event_at"], early["occurred_at"])
            self.assertEqual(session["last_event_at"], late["occurred_at"])
            db.close()

    def test_skip_go_analysis_invalidates_previous_report(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            report = root / "interaction_report.json"
            report.write_text('{"stale":true}')
            stage = root / "go_analysis_quality.json"
            stage.write_text('{"stale":true}')
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            with (patch.object(h, "load_manifest", return_value=manifest),
                    patch.object(h, "build_index", return_value=(sqlite3.connect(":memory:"), {})),
                    patch.object(h, "export_datasets", return_value={}),
                    contextlib.redirect_stdout(io.StringIO())):
                h.main(["analyze", "--organization-id", ORG, "--profile", "synthetic",
                    "--data-dir", str(root), "--skip-go-analysis"])
            self.assertFalse(report.exists())
            self.assertFalse(stage.exists())

    def test_go_analysis_records_current_window_and_report_checksum(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            manifest = h.empty_manifest(ORG)
            manifest["scan"].update(complete=True, generation=7)
            quality = {"manifest_generation": 7, "event_window_start": "2026-12-01T00:00:00+00:00",
                "event_window_end": "2026-12-02T00:00:00+00:00"}
            def fake_go(command, **_kwargs):
                Path(command[command.index("--report") + 1]).write_text("{}")
                return SimpleNamespace(returncode=0, stderr="")
            with (patch.object(h, "load_manifest", return_value=manifest),
                    patch.object(h, "build_index", return_value=(sqlite3.connect(":memory:"), {})),
                    patch.object(h, "export_datasets", return_value=quality),
                    patch.object(h.subprocess, "run", side_effect=fake_go),
                    contextlib.redirect_stdout(io.StringIO())):
                h.main(["analyze", "--organization-id", ORG, "--profile", "synthetic",
                    "--data-dir", str(root), "--since", quality["event_window_start"],
                    "--until", quality["event_window_end"]])
            stage = json.loads((root / "go_analysis_quality.json").read_text())
            self.assertEqual(stage["manifest_generation"], 7)
            self.assertEqual(stage["event_window_end"], quality["event_window_end"])
            self.assertEqual(stage["report_sha256"], hashlib.sha256(b"{}").hexdigest())

    def test_strict_window_preserves_fractional_boundaries(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            before = event("before", 1)
            before["occurred_at"] = "2026-12-01T00:00:00.100Z"
            at_start = event("start", 2)
            at_start["occurred_at"] = "2026-12-01T00:00:00.500Z"
            at_end = event("end", 3)
            at_end["occurred_at"] = "2026-12-01T00:00:01.250Z"
            after = event("after", 4)
            after["occurred_at"] = "2026-12-01T00:00:01.251Z"
            key, item = make_object(root, [before, at_start, at_end, after])
            manifest = h.empty_manifest(ORG)
            manifest["scan"]["complete"] = True
            manifest["objects"] = {key: item}
            db, _ = h.build_index(manifest, root, ORG)
            result = h.export_datasets(manifest, db, root, ORG,
                dt.datetime.fromisoformat("2026-12-01T00:00:00.500+00:00"),
                dt.datetime.fromisoformat("2026-12-01T00:00:01.250+00:00"))
            self.assertEqual(result["strict_window"]["events"], 2)
            self.assertEqual(result["strict_window"]["event_types"]["question"], 2)
            db.close()

    def test_partial_archive_never_claims_complete_session(self):
        start = event("start", 1, "session_started", "")
        end = event("end", 2, "session_ended", "")
        checkpoint = event("checkpoint", 0, "telemetry_checkpoint", "")
        checkpoint["payload"]["completeness"] = {"attempted_events": 2, "last_sequence": 2,
            "queue_dropped_events": 0, "sink_failed_events": 0, "omitted_events": 0,
            "session_started_observed": True, "session_ended_observed": True,
            "capture_kinds": ["session_started", "session_ended"], "include_redacted_text": False}
        self.assertEqual(h.summarize_session([start, end, checkpoint], True)[0], "complete")
        self.assertEqual(h.summarize_session([start, end, checkpoint], False)[0], "unverified")

    def test_normalizes_event_without_losing_source_or_event_time(self):
        original = event("event-1", 7, "user_input", "redacted")
        normalized = h.normalized_event(SOURCE, original)
        self.assertEqual(normalized["source_id"], SOURCE)
        self.assertEqual(normalized["timestamp"], original["occurred_at"])
        self.assertEqual(normalized["sequence"], 7)
        self.assertEqual(normalized["kind"], "user_input")
        self.assertEqual(normalized["text"], "redacted")


if __name__ == "__main__":
    unittest.main()
