#!/usr/bin/env python3
"""Bounded, read-only GitHub enrichment for local Bridge telemetry datasets.

Only verified GitHub identifiers are exported. Raw event text remains in the
restricted SQLite archive and is never sent to GitHub.
"""

import argparse
import collections
import json
from pathlib import Path
import re
import sqlite3
import subprocess
import zlib

TARGETS = {"orchael/bridgectl", "orchael/bridge", "everydaydevopsio/ballast", "everydaydevopsio/bosun"}
PR_URL = re.compile(r"https://github\.com/(orchael|everydaydevopsio)/(bridgectl|bridge|ballast|bosun)/pull/(\d+)(?!\d)")
SHA = re.compile(r"[0-9a-f]{40}\Z")


def gh_get(path):
    result = subprocess.run(["gh", "api", path], capture_output=True, text=True, check=False)
    if result.returncode:
        if "HTTP 404" in result.stderr or "Not Found" in result.stderr:
            return None
        raise RuntimeError("GitHub API unavailable or unauthorized; correlation was not completed")
    return json.loads(result.stdout)


def verified_start_commit(commit, repositories, get=gh_get):
    if not isinstance(commit, str) or not SHA.fullmatch(commit):
        return None
    hits = []
    for repository in sorted(repositories):
        if repository not in TARGETS:
            continue
        result = get(f"repos/{repository}/commits/{commit}")
        if result and result.get("sha") == commit:
            hits.append(repository)
    return hits[0] if len(hits) == 1 else None


def classify_join(repository, start_verified, explicit_pr, pr_verified, source_kind):
    if explicit_pr and pr_verified and repository == explicit_pr[0] and source_kind == "provider_output":
        return "probable"  # transcript link can still quote an unrelated PR
    if explicit_pr and pr_verified and repository and repository != explicit_pr[0]:
        return "ambiguous"
    if repository and start_verified:
        return "exact_start_only"
    return "unavailable"


def session_candidates(db, max_text_events=2000000):
    contexts = collections.defaultdict(list)
    prs = collections.defaultdict(set)
    count = 0
    rows = db.execute("SELECT source_id,session_id,event_type,event_json FROM events WHERE event_type IN ('session_context','provider_output','user_input') ORDER BY source_id,session_id,occurred_at")
    for source, session, kind, blob in rows:
        key = source, session
        event = json.loads(zlib.decompress(blob))
        if kind == "session_context":
            context = event.get("payload", {}).get("context", {})
            contexts[key].append({"repository_ref": event.get("repository_ref") or context.get("repository_id"),
                "start_commit": context.get("commit_sha"), "branch": context.get("branch")})
        elif count < max_text_events:
            count += 1
            text = event.get("payload", {}).get("text", "")
            if isinstance(text, str):
                for owner, name, number in PR_URL.findall(text):
                    repo = f"{owner}/{name}"
                    if repo in TARGETS:
                        prs[key].add((repo, int(number), kind))
    return contexts, prs, count


def enrich(data_dir, mapping_file=None, max_remote_commits=100, max_remote_prs=100):
    data_dir = Path(data_dir).resolve()
    mapping = json.loads(Path(mapping_file).read_text()) if mapping_file else {}
    if any(repo not in TARGETS for repo in mapping.values()):
        raise ValueError("mapping contains an out-of-scope repository")
    db = sqlite3.connect(f"file:{data_dir / 'telemetry_compact.sqlite'}?mode=ro", uri=True)
    contexts, prs, scanned = session_candidates(db)
    db.close()
    sessions = [json.loads(line) for line in (data_dir / "datasets" / "sessions.jsonl").open()]
    results = []
    remote_checks = 0
    pr_cache = {}
    for session in sessions:
        key = session["source_id"], session["session_id"]
        choices = {(x.get("repository_ref"), x.get("start_commit"), x.get("branch")) for x in contexts.get(key, [])}
        if len(choices) == 1:
            ref, commit, branch = next(iter(choices))
        else:
            ref = commit = branch = None
        repository = mapping.get(ref)
        verified = False
        if commit and remote_checks < max_remote_commits:
            candidates = [repository] if repository else sorted(TARGETS)
            match = verified_start_commit(commit, candidates)
            remote_checks += len(candidates)
            if match:
                repository, verified = match, True
        verified_prs = []
        for repo, number, kind in sorted(prs.get(key, [])):
            if (repo, number) not in pr_cache and len(pr_cache) < max_remote_prs:
                pr_cache[(repo, number)] = gh_get(f"repos/{repo}/pulls/{number}")
            pr = pr_cache.get((repo, number))
            if pr and pr.get("number") == number:
                verified_prs.append((repo, number, kind, pr))
        best = None
        for repo, number, kind, pr in verified_prs:
            classification = classify_join(repository, verified, (repo, number), True, kind)
            if classification in ("probable", "ambiguous"):
                best = {"repository": repo, "pr_number": number, "pr_head_sha": pr.get("head", {}).get("sha"),
                    "pr_merged_at": pr.get("merged_at"), "join": classification,
                    "evidence": "explicit_pr_url_in_redacted_transcript_and_github_verified"}
                break
        if best is None:
            best = {"repository": repository, "join": "exact_start_only" if verified else "unavailable",
                    "evidence": "verified_start_commit" if verified else "insufficient_git_context"}
        results.append({"organization_id": session["organization_id"], "source_id": key[0],
            "session_id": key[1], "repository_ref": ref, "start_commit": commit,
            "branch": branch, **best})
    target = data_dir / "datasets" / "github_associations.jsonl"
    with target.open("w", encoding="utf-8") as out:
        for row in results:
            out.write(json.dumps(row, separators=(",", ":")) + "\n")
    summary = {"sessions": len(results), "joins": dict(collections.Counter(row["join"] for row in results)),
        "contexts_with_commit": sum(bool(row["start_commit"]) for row in results),
        "remote_commit_checks": remote_checks, "text_events_scanned": scanned,
        "verified_pr_identifiers": len(pr_cache)}
    (data_dir / "github_quality.json").write_text(json.dumps(summary, indent=2))
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", required=True)
    parser.add_argument("--mapping-file")
    parser.add_argument("--max-remote-commits", type=int, default=100)
    parser.add_argument("--max-remote-prs", type=int, default=100)
    args = parser.parse_args()
    print(json.dumps(enrich(args.data_dir, args.mapping_file, args.max_remote_commits, args.max_remote_prs)))


if __name__ == "__main__":
    main()
