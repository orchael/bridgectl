#!/usr/bin/env python3
"""Read-only GitHub outcome metadata for already verified local PR candidates."""

import argparse
import collections
import json
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import zlib


def gh(path):
    response = subprocess.run(["gh", "api", path], capture_output=True, text=True, check=False)
    if response.returncode:
        if "HTTP 404" in response.stderr or "Not Found" in response.stderr:
            return None
        raise RuntimeError("GitHub API unavailable or unauthorized; outcome enrichment was not completed")
    return json.loads(response.stdout)


def summarize(data_dir):
    data_dir = Path(data_dir).resolve()
    rows = [json.loads(line) for line in (data_dir / "datasets/github_associations.jsonl").open()]
    candidates = {(r["repository"], r["pr_number"]) for r in rows
                  if r.get("join") == "probable" and r.get("repository") and r.get("pr_number")}
    db = sqlite3.connect(f"file:{data_dir / 'telemetry_compact.sqlite'}?mode=ro", uri=True)
    details = []
    for repo, number in sorted(candidates):
        pr = gh(f"repos/{repo}/pulls/{number}")
        if not pr or pr.get("number") != number:
            details.append({"repository": repo, "pr_number": number, "verified": False})
            continue
        head = pr.get("head", {}).get("sha")
        reviews = gh(f"repos/{repo}/pulls/{number}/reviews?per_page=100")
        commits = gh(f"repos/{repo}/pulls/{number}/commits?per_page=100")
        checks = gh(f"repos/{repo}/commits/{head}/check-runs?per_page=100") if head else None
        runs = gh(f"repos/{repo}/actions/runs?head_sha={head}&per_page=100") if head else None
        mentions = creation_phrases = head_sha_mentions = 0
        for association in rows:
            if association.get("repository") != repo or association.get("pr_number") != number:
                continue
            needle = f"github.com/{repo}/pull/{number}"
            for (blob,) in db.execute("SELECT event_json FROM events WHERE organization_id=? AND source_id=? AND session_id=? AND event_type='provider_output'",
                    (association["organization_id"], association["source_id"], association["session_id"])):
                text = json.loads(zlib.decompress(blob)).get("payload", {}).get("text", "")
                if not isinstance(text, str) or needle not in text:
                    continue
                mentions += 1
                creation_phrases += bool(re.search(r"created (?:a )?(?:pull request|PR)|pull request created|gh pr create", text, re.I))
                head_sha_mentions += bool(head and head in text)
        details.append({"repository": repo, "pr_number": number, "verified": True,
            "head_sha": head, "base_sha": pr.get("base", {}).get("sha"),
            "created_at": pr.get("created_at"), "merged_at": pr.get("merged_at"),
            "merged": bool(pr.get("merged_at")), "commit_count": len(commits) if isinstance(commits, list) else None,
            "reviews": dict(collections.Counter(r.get("state") for r in reviews)) if isinstance(reviews, list) else None,
            "bosun_review_count": sum("bosun" in (r.get("user", {}).get("login") or "").lower() for r in reviews) if isinstance(reviews, list) else None,
            "check_conclusions": dict(collections.Counter(c.get("conclusion") for c in checks.get("check_runs", []))) if isinstance(checks, dict) else None,
            "workflow_conclusions": dict(collections.Counter(r.get("conclusion") for r in runs.get("workflow_runs", []))) if isinstance(runs, dict) else None,
            "provider_output_mentions": mentions, "creation_phrase_hits": creation_phrases,
            "head_sha_mentions_in_pr_url_output": head_sha_mentions,
            "limitations": "PR metadata is verified; session-to-PR outcome attribution remains probable only"})
    db.close()
    path = data_dir / "github_outcomes.json"
    path.write_text(json.dumps({"candidate_prs": len(candidates), "details": details}, indent=2))
    os.chmod(path, 0o600)
    return {"candidate_prs": len(candidates), "verified": sum(d.get("verified", False) for d in details)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", required=True)
    args = parser.parse_args()
    os.umask(0o077)
    print(json.dumps(summarize(args.data_dir)))


if __name__ == "__main__":
    main()
