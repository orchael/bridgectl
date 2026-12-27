#!/usr/bin/env python3
"""Read-only GitHub outcome metadata for already verified local PR candidates."""

import argparse
import collections
import hashlib
import json
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import zlib

from telemetry_github import PR_URL


def gh(path):
    response = subprocess.run(["gh", "api", path], capture_output=True, text=True, check=False)
    if response.returncode:
        if "HTTP 404" in response.stderr or "Not Found" in response.stderr:
            return None
        raise RuntimeError("GitHub API unavailable or unauthorized; outcome enrichment was not completed")
    return json.loads(response.stdout)


def paginated(path, field=None, max_pages=10):
    items = []
    for page in range(1, max_pages + 1):
        separator = "&" if "?" in path else "?"
        response = gh(f"{path}{separator}per_page=100&page={page}")
        if response is None:
            return None, False
        batch = response.get(field, []) if field else response
        if not isinstance(batch, list):
            raise ValueError("unexpected paginated GitHub response")
        items.extend(batch)
        total = response.get("total_count") if field else None
        if len(batch) < 100 or (type(total) is int and len(items) >= total):
            return items, False
    return items, True


def mentions_pr(text, repo, number):
    return isinstance(text, str) and any(f"{owner}/{name}" == repo and int(pr_number) == number
        for owner, name, pr_number in PR_URL.findall(text))


def summarize(data_dir):
    data_dir = Path(data_dir).resolve()
    path = data_dir / "datasets/github_associations.jsonl"
    github_quality = json.loads((data_dir / "github_quality.json").read_text())
    association_sha256 = hashlib.sha256(path.read_bytes()).hexdigest()
    if github_quality.get("association_sha256") != association_sha256:
        raise ValueError("GitHub associations do not match completed enrichment")
    rows = [json.loads(line) for line in path.open()]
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
        reviews, reviews_truncated = paginated(f"repos/{repo}/pulls/{number}/reviews")
        commits, commits_truncated = paginated(f"repos/{repo}/pulls/{number}/commits")
        checks, checks_truncated = paginated(f"repos/{repo}/commits/{head}/check-runs", "check_runs") if head else (None, False)
        runs, runs_truncated = paginated(f"repos/{repo}/actions/runs?head_sha={head}", "workflow_runs") if head else (None, False)
        mentions = creation_phrases = head_sha_mentions = 0
        for association in rows:
            if association.get("repository") != repo or association.get("pr_number") != number:
                continue
            for (blob,) in db.execute("SELECT event_json FROM events WHERE organization_id=? AND source_id=? AND session_id=? AND event_type='provider_output'",
                    (association["organization_id"], association["source_id"], association["session_id"])):
                text = json.loads(zlib.decompress(blob)).get("payload", {}).get("text", "")
                if not mentions_pr(text, repo, number):
                    continue
                mentions += 1
                creation_phrases += bool(re.search(r"created (?:a )?(?:pull request|PR)|pull request created|gh pr create", text, re.I))
                head_sha_mentions += bool(head and head in text)
        details.append({"repository": repo, "pr_number": number, "verified": True,
            "head_sha": head, "base_sha": pr.get("base", {}).get("sha"),
            "created_at": pr.get("created_at"), "merged_at": pr.get("merged_at"),
            "merged": bool(pr.get("merged_at")), "commit_count": len(commits) if commits is not None and not commits_truncated else None,
            "reviews": dict(collections.Counter(r.get("state") for r in reviews)) if reviews is not None and not reviews_truncated else None,
            "bosun_review_count": sum("bosun" in (r.get("user", {}).get("login") or "").lower() for r in reviews) if reviews is not None and not reviews_truncated else None,
            "check_conclusions": dict(collections.Counter(c.get("conclusion") for c in checks)) if checks is not None and not checks_truncated else None,
            "workflow_conclusions": dict(collections.Counter(r.get("conclusion") for r in runs)) if runs is not None and not runs_truncated else None,
            "truncated": {"reviews": reviews_truncated, "commits": commits_truncated,
                "checks": checks_truncated, "workflows": runs_truncated},
            "provider_output_mentions": mentions, "creation_phrase_hits": creation_phrases,
            "head_sha_mentions_in_pr_url_output": head_sha_mentions,
            "limitations": "PR metadata is verified; session-to-PR outcome attribution remains probable only"})
    db.close()
    path = data_dir / "github_outcomes.json"
    generation = github_quality.get("manifest_generation") or 0
    path.write_text(json.dumps({"candidate_prs": len(candidates), "details": details,
        "association_sha256": association_sha256,
        "manifest_generation": generation,
        "event_window_start": github_quality["event_window_start"],
        "event_window_end": github_quality["event_window_end"]}, indent=2))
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
