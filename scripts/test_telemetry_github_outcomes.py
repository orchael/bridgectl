"""Synthetic GitHub pagination and exact PR mention tests."""

import unittest
from unittest.mock import patch

import telemetry_github_outcomes as outcomes


class OutcomeTests(unittest.TestCase):
    def test_paginates_and_marks_truncation(self):
        with patch.object(outcomes, "gh", side_effect=[[{"id": i} for i in range(100)], [{"id": 100}]]) as get:
            rows, truncated = outcomes.paginated("repos/orchael/bridgectl/pulls/1/reviews")
        self.assertEqual(len(rows), 101)
        self.assertFalse(truncated)
        self.assertIn("page=2", get.call_args_list[1].args[0])
        with patch.object(outcomes, "gh", return_value=[{}] * 100):
            rows, truncated = outcomes.paginated("repos/orchael/bridgectl/pulls/1/reviews", max_pages=1)
        self.assertEqual(len(rows), 100)
        self.assertTrue(truncated)

    def test_pr_number_boundary(self):
        text = "Created https://github.com/orchael/bridgectl/pull/10"
        self.assertFalse(outcomes.mentions_pr(text, "orchael/bridgectl", 1))
        self.assertTrue(outcomes.mentions_pr(text, "orchael/bridgectl", 10))


if __name__ == "__main__":
    unittest.main()
