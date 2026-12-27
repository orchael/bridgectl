"""Synthetic regression cases for logical-question reconstruction."""

import unittest

from telemetry_questions import reconstruct

ORG = "11111111-1111-4111-8111-111111111111"
SOURCE = "22222222-2222-4222-8222-222222222222"
SESSION = "synthetic-session"


def event(kind, eid, second, sequence, **payload):
    return {"event_type": kind, "event_id": eid,
        "occurred_at": f"2026-12-01T00:00:{second:02d}Z",
        "provider": "codex", "session_id": SESSION,
        "payload": {"sequence": sequence, **payload}}


class LogicalQuestionTests(unittest.TestCase):
    def run_case(self, events, status="complete"):
        return reconstruct(events, ORG, SOURCE, SESSION, status)

    def test_repeated_terminal_redraw_is_one_question(self):
        events = [event("provider_output", "output-1", 0, 1, terminal={"version": 1}),
            event("question", "q1", 1, 2, fingerprint="same", text="Proceed?", **{"class": "confirmation"}),
            event("provider_output", "output-2", 2, 3, terminal={"version": 1}),
            event("question", "q2", 3, 4, fingerprint="same", text="Proceed?", **{"class": "confirmation"})]
        questions, duplicates, orphans = self.run_case(events)
        self.assertEqual(len(questions), 1)
        self.assertEqual(questions[0]["event_ids"], ["q1", "q2"])
        self.assertEqual(questions[0]["resolution"], "unresolved")
        self.assertEqual(duplicates[0]["reason"], "rapid_redraw")
        self.assertTrue(duplicates[0]["terminal_snapshot_supported"])
        self.assertEqual(orphans, [])

    def test_same_question_after_answer_is_legitimate_repeat(self):
        questions, duplicates, _ = self.run_case([
            event("question", "q1", 1, 1, fingerprint="same", text="Proceed?"),
            event("answer", "a1", 2, 2, fingerprint="same", decision="accepted"),
            event("question", "q2", 3, 3, fingerprint="same", text="Proceed?")])
        self.assertEqual(len(questions), 2)
        self.assertEqual(len(duplicates), 0)
        self.assertEqual(questions[0]["resolution"], "answered")
        self.assertEqual(questions[0]["wait_ms"], 1000)
        self.assertEqual(questions[1]["repeat_reason"], "after_answer")

    def test_fragmented_input_without_submission_keeps_question_open(self):
        questions, duplicates, _ = self.run_case([
            event("question", "q1", 1, 1, fingerprint="same", text="Proceed?"),
            event("user_input", "i1", 2, 2, text="y"),
            event("question", "q2", 3, 3, fingerprint="same", text="Proceed?"),
            event("user_input", "i2", 4, 4, text="\n"),
            event("question", "q3", 5, 5, fingerprint="same", text="Proceed?")])
        self.assertEqual(len(questions), 2)
        self.assertEqual(len(duplicates), 1)
        self.assertEqual(questions[0]["resolution"], "unresolved_after_human_input")
        self.assertEqual(questions[1]["repeat_reason"], "after_human_submission")

    def test_similar_wording_is_new_question(self):
        questions, duplicates, _ = self.run_case([
            event("question", "q1", 1, 1, fingerprint="canonical", text="Open path A?"),
            event("question", "q2", 2, 2, fingerprint="canonical", text="Open path B?")])
        self.assertEqual(len(questions), 2)
        self.assertEqual(len(duplicates), 0)
        self.assertEqual(questions[1]["repeat_reason"], "similar_wording_new_question")

    def test_missing_answer_is_unverified_in_incomplete_session(self):
        questions, duplicates, orphans = self.run_case([
            event("question", "q1", 1, 1, fingerprint="same", text="Proceed?"),
            event("answer", "a2", 2, 2, fingerprint="other", decision="unknown")], "incomplete")
        self.assertEqual(questions[0]["resolution"], "unverified")
        self.assertEqual(len(duplicates), 0)
        self.assertEqual(len(orphans), 1)

    def test_missing_fingerprints_never_create_exact_matches_or_redraws(self):
        questions, duplicates, orphans = self.run_case([
            event("question", "q1", 1, 1, text="Proceed?"),
            event("question", "q2", 2, 2, text="Proceed?"),
            event("answer", "a1", 3, 3, decision="accepted")])
        self.assertEqual(len(questions), 2)
        self.assertEqual(duplicates, [])
        self.assertEqual([q["resolution"] for q in questions], ["unverified", "unverified"])
        self.assertEqual(orphans[0]["reason"], "missing_fingerprint")

    def test_answers_match_latest_pending_question_for_same_fingerprint(self):
        questions, duplicates, orphans = self.run_case([
            event("question", "q1", 1, 1, fingerprint="same", text="First?"),
            event("question", "q2", 2, 2, fingerprint="same", text="Second?"),
            event("answer", "a2", 3, 3, fingerprint="same"),
            event("answer", "a1", 4, 4, fingerprint="same")])
        self.assertEqual([q["answer_event_id"] for q in questions], ["a1", "a2"])
        self.assertEqual(duplicates, [])
        self.assertEqual(orphans, [])


if __name__ == "__main__":
    unittest.main()
