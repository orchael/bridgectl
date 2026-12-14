import unittest
import json
import sqlite3
import zlib
from types import SimpleNamespace
from unittest.mock import patch

import telemetry_github as g


class CorrelationTests(unittest.TestCase):
    def test_commit_verification_never_exceeds_remaining_request_budget(self):
        self.assertFalse(g.within_remote_budget(["repo-a", "repo-b"], 2, 3))
        self.assertTrue(g.within_remote_budget(["repo-a"], 2, 3))

    def test_unprocessable_commit_lookup_is_not_a_verified_join(self):
        response = SimpleNamespace(returncode=1, stderr="HTTP 422: invalid commit reference", stdout="")
        with patch.object(g.subprocess, "run", return_value=response):
            self.assertIsNone(g.gh_get("repos/orchael/bridgectl/commits/" + "a" * 40))
            with self.assertRaisesRegex(RuntimeError, "422"):
                g.gh_get("repos/orchael/bridgectl/pulls/1")

    def test_matching_pr_wins_over_earlier_ambiguous_reference(self):
        candidates = [("everydaydevopsio/ballast", 1, "provider_output", {"head": {"sha": "a"}}),
            ("orchael/bridgectl", 2, "provider_output", {"head": {"sha": "b"}})]
        selected = g.select_pr_candidate("orchael/bridgectl", True, candidates)
        self.assertEqual(selected["join"], "probable")
        self.assertEqual(selected["pr_number"], 2)
        repeated = g.select_pr_candidate("orchael/bridgectl", True, candidates + [
            ("orchael/bridgectl", 3, "provider_output", {})])
        self.assertEqual(repeated["join"], "ambiguous")
        self.assertEqual(len(repeated["pr_candidates"]), 3)
        budget_limited = g.select_pr_candidate("orchael/bridgectl", True,
            [candidates[1]], verification_complete=False)
        self.assertEqual(budget_limited["join"], "ambiguous")
        self.assertEqual(budget_limited["evidence"], "pr_verification_budget_exhausted")

    def test_text_budget_applies_only_to_selected_composite_sessions(self):
        db = sqlite3.connect(":memory:")
        db.execute("CREATE TABLE events (organization_id TEXT, source_id TEXT, session_id TEXT, event_type TEXT, occurred_at TEXT, event_id TEXT, event_json BLOB)")
        for session in ("old", "current"):
            event = {"event_type": "provider_output", "payload": {"text": "https://github.com/orchael/bridgectl/pull/2"}}
            db.execute("INSERT INTO events VALUES (?,?,?,?,?,?,?)", ("org", "source", session,
                "provider_output", "2026-12-01T00:00:00Z", session, zlib.compress(json.dumps(event).encode())))
        _, prs, scanned, truncated = g.session_candidates(db, {("org", "source", "current")}, max_text_events=1)
        self.assertEqual(scanned, 1)
        self.assertFalse(truncated)
        self.assertEqual(len(prs[("org", "source", "current")]), 1)
        self.assertNotIn(("org", "source", "old"), prs)
        db.close()

    def test_starting_commit_is_not_an_outcome(self):
        self.assertEqual(g.classify_join("orchael/bridgectl", True, None, False, ""), "exact_start_only")

    def test_explicit_pr_link_requires_matching_verified_repository(self):
        self.assertEqual(g.classify_join("orchael/bridgectl", True, ("orchael/bridgectl", 5), True, "provider_output"), "probable")
        self.assertEqual(g.classify_join("orchael/bridgectl", True, ("orchael/bridge", 5), True, "provider_output"), "ambiguous")
        self.assertEqual(g.classify_join("orchael/bridgectl", True, ("orchael/bridgectl", 5), True, "user_input"), "exact_start_only")

    def test_commit_must_match_exact_sha_in_one_target_repo(self):
        sha = "a" * 40
        calls = []
        def get(path):
            calls.append(path)
            return {"sha": sha} if path.startswith("repos/orchael/bridge/") else None
        self.assertEqual(g.verified_start_commit(sha, {"orchael/bridge", "orchael/bridgectl"}, get), "orchael/bridge")
        self.assertEqual(len(calls), 2)
        self.assertIsNone(g.verified_start_commit("short", {"orchael/bridge"}, get))


if __name__ == "__main__":
    unittest.main()
