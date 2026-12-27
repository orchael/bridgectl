"""Synthetic evaluation workflow tests; no private examples are committed."""

import unittest
import json
import sqlite3
import hashlib
from pathlib import Path
import tempfile
import zlib

from telemetry_evaluation import attach_review_context, identity, score, score_items, select_items


def event(kind, eid, cls=None):
    return {"event_type": kind, "event_id": eid, "session_id": "synthetic-session",
        "source_id": "synthetic-source", "organization_id": "synthetic-org",
        "occurred_at": "2026-12-01T00:00:00Z", "provider": "codex",
        "payload": {"class": cls, "text": "Synthetic example?", "decision": "accepted"}}


class EvaluationTests(unittest.TestCase):
    def test_private_review_context_links_first_question_and_answer(self):
        db = sqlite3.connect(":memory:")
        db.execute("CREATE TABLE events (organization_id TEXT, source_id TEXT, session_id TEXT, event_id TEXT, event_type TEXT, occurred_at TEXT, event_json BLOB)")
        for kind, eid in (("question", "q1"), ("question", "q2"), ("answer", "a1")):
            row = event(kind, eid, "permission")
            db.execute("INSERT INTO events VALUES (?,?,?,?,?,?,?)", (row["organization_id"],
                row["source_id"], row["session_id"], eid, kind, row["occurred_at"],
                zlib.compress(json.dumps(row).encode())))
        items, _ = select_items([event("question", "q2", "permission"), event("answer", "a1")], {identity(event("question", "q2"))})
        logical = [{"organization_id": "synthetic-org", "source_id": "synthetic-source",
            "session_id": "synthetic-session", "event_ids": ["q1", "q2"],
            "first_event_id": "q1", "answer_event_id": "a1",
            "logical_question_id": "synthetic-logical", "resolution": "answered"}]
        attach_review_context(items, logical, db)
        question = next(i for i in items if i["event_id"] == "q2")
        self.assertEqual({r["role"] for r in question["related_private_context"]},
            {"first_question", "correlated_answer"})
        answer = next(i for i in items if i["event_id"] == "a1")
        self.assertEqual(answer["related_private_context"][0]["role"], "first_question")
        db.close()

    def test_sample_is_deterministic_and_stratified(self):
        events = [event("question", "q1", "permission"), event("question", "q2", "choice"),
            event("provider_output", "o1"), event("answer", "a1"), event("user_input", "i1")]
        redraw = {identity(event("question", "q2"))}
        first, counts = select_items(events, redraw)
        second, _ = select_items(reversed(events), redraw)
        self.assertEqual({x["item_id"] for x in first}, {x["item_id"] for x in second})
        self.assertEqual(len(first), 5)
        self.assertEqual(counts["redraw:codex"], 1)
        self.assertFalse(next(x for x in first if x["event_id"] == "o1")["detector_question"])

    def test_scoring_requires_human_review_and_uses_explicit_denominators(self):
        items, _ = select_items([event("question", "q1", "permission"),
            event("provider_output", "o1")], set())
        ignored = [{"item_id": items[0]["item_id"], "review_method": "llm", "reviewer": "bot",
            "actual_question": True}]
        self.assertEqual(score_items(items, ignored)["reviewed_items"], 0)
        labels = [{"item_id": item["item_id"], "review_method": "human", "reviewer": "tester",
            "actual_question": item["detector_question"], "permission_request": item["detector_question"]}
            for item in items]
        result = score_items(items, labels)
        self.assertEqual(result["question_precision"], 1.0)
        self.assertEqual(result["question_recall_provisional"], 1.0)
        self.assertEqual(result["denominators"]["question"], 2)

    def test_composite_identity_prevents_cross_source_label_collision(self):
        first = event("question", "same-id", "permission")
        second = dict(first, source_id="another-source")
        items, _ = select_items([first, second], {identity(first)})
        self.assertEqual(len({item["item_id"] for item in items}), 2)
        self.assertTrue(next(item for item in items if item["source_id"] == "synthetic-source")["detector_duplicate"])
        self.assertFalse(next(item for item in items if item["source_id"] == "another-source")["detector_duplicate"])
        with self.assertRaisesRegex(ValueError, "duplicate label"):
            score_items(items, [{"item_id": items[0]["item_id"]}] * 2)

    def test_unobservable_decision_is_excluded_from_accuracy(self):
        answers = [event("answer", "a1"), event("answer", "a2")]
        answers[0]["payload"]["decision"] = "unknown"
        items, _ = select_items(answers, set())
        labels = [{"item_id": item["item_id"], "review_method": "human", "reviewer": "tester",
            "approval_decision": "none" if item["event_id"] == "a1" else "accepted"}
            for item in items]
        result = score_items(items, labels)
        self.assertEqual(result["decision_unobservable"], 1)
        self.assertEqual(result["denominators"]["decision"], 1)
        self.assertEqual(result["approval_decision_accuracy"], 1.0)

    def test_scored_review_carries_sample_identity_and_rejects_changed_items(self):
        with tempfile.TemporaryDirectory() as temp:
            review = Path(temp) / "classifier-review"
            review.mkdir()
            items, _ = select_items([event("question", "q1", "permission")], set())
            encoded = json.dumps(items[0]) + "\n"
            (review / "items.jsonl").write_text(encoded)
            sample_id = hashlib.sha256(encoded.encode()).hexdigest()
            (review / "summary.json").write_text(json.dumps({
                "manifest_generation": 1, "event_window_start": "2026-12-01T00:00:00Z",
                "event_window_end": "2026-12-02T00:00:00Z", "analyzer_version": "synthetic-v1",
                "sample_version": "classifier-review-v2", "sample_id": sample_id}))
            (review / "labels.jsonl").write_text(json.dumps({"item_id": items[0]["item_id"],
                "review_method": "human", "reviewer": "tester", "actual_question": True}) + "\n")
            result = score(temp)
            self.assertEqual(result["sample_id"], sample_id)
            (review / "items.jsonl").write_text(encoded + "\n")
            with self.assertRaisesRegex(ValueError, "provenance"):
                score(temp)


if __name__ == "__main__":
    unittest.main()
