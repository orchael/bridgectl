"""Synthetic tests for private, resumable terminal labeling."""

import hashlib
import json
from pathlib import Path
import tempfile
import unittest

from telemetry_label import load_review, progress, review_items


class LabelTests(unittest.TestCase):
    def test_saves_each_human_label_and_resumes_without_overwrite(self):
        with tempfile.TemporaryDirectory() as temp:
            review = Path(temp) / "classifier-review"
            review.mkdir()
            items = [
                {"item_id": "one", "stratum": "question:permission:codex",
                    "provider": "codex", "occurred_at": "2026-12-01T00:00:00Z",
                    "text_for_private_review": "Synthetic permission?", "related_private_context": []},
                {"item_id": "two", "stratum": "answer:codex", "provider": "codex",
                    "occurred_at": "2026-12-01T00:00:01Z", "text_for_private_review": "Yes",
                    "related_private_context": []},
            ]
            encoded = "".join(json.dumps(item) + "\n" for item in items)
            (review / "items.jsonl").write_text(encoded)
            (review / "summary.json").write_text(json.dumps({"sample_id": hashlib.sha256(encoded.encode()).hexdigest()}))
            answers = iter(["y", "p", "n", "y"])
            first = review_items(temp, "tester", limit=1, input_fn=lambda _: next(answers), output=lambda _: None)
            self.assertEqual(first, {"reviewed": 1, "total": 2, "remaining": 1})
            self.assertEqual((review / "labels.jsonl").stat().st_mode & 0o777, 0o600)
            answers = iter(["y", "a"])
            second = review_items(temp, "tester", input_fn=lambda _: next(answers), output=lambda _: None)
            self.assertEqual(second["reviewed"], 2)
            _, _, labels = load_review(temp)
            self.assertEqual(labels[0]["true_class"], "permission")
            self.assertEqual(labels[1]["approval_decision"], "accepted")
            self.assertEqual(progress(items, labels)["remaining"], 0)

    def test_rejects_changed_sample_before_labeling(self):
        with tempfile.TemporaryDirectory() as temp:
            review = Path(temp) / "classifier-review"
            review.mkdir()
            (review / "items.jsonl").write_text('{"item_id":"one"}\n')
            (review / "summary.json").write_text(json.dumps({"sample_id": "incorrect"}))
            with self.assertRaisesRegex(ValueError, "checksum mismatch"):
                load_review(temp)


if __name__ == "__main__":
    unittest.main()
