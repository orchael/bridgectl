import unittest
from unittest.mock import Mock

import telemetry_github as g


class CorrelationTests(unittest.TestCase):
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
