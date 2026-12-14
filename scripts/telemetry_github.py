#!/usr/bin/env python3
"""Bounded, read-only GitHub enrichment for local Bridge telemetry datasets.

Only verified GitHub identifiers are exported. Raw event text remains in the
restricted SQLite archive and is never sent to GitHub.
"""

import argparse
import collections
import hashlib
import json
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import time
import zlib

TARGETS = {"orchael/bridgectl", "orchael/bridge", "everydaydevopsio/ballast", "everydaydevopsio/bosun"}
PR_URL = re.compile(r"https://github\.com/(orchael|everydaydevopsio)/(bridgectl|bridge|ballast|bosun)/pull/(\d+)(?!\d)")
SHA = re.compile(r"[0-9a-f]{40}\Z")


def gh_get(path):
    for attempt in range(3):
        try:
            result = subprocess.run(["gh", "api", path], capture_output=True, text=True,
                check=False, timeout=60)
        except subprocess.TimeoutExpired:
            if attempt < 2:
                time.sleep(2 ** attempt)
                continue
            raise RuntimeError("GitHub API timed out; correlation was not completed") from None
        if result.returncode == 0:
            return json.loads(result.stdout)
        if ("HTTP 404" in result.stderr or "Not Found" in result.stderr
                or "/commits/" in path and "HTTP 422" in result.stderr):
            return None
        status = re.search(r"HTTP (\d{3})", result.stderr)
        code = int(status.group(1)) if status else None
        if (code == 429 or code is not None and code >= 500) and attempt < 2:
            time.sleep(2 ** attempt)
            continue
        raise RuntimeError(f"GitHub API unavailable ({code or 'transport error'}); correlation was not completed")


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


def select_pr_candidate(repository, start_verified, verified_prs, verification_complete=True):
    probable, ambiguous = [], []
    for repo, number, kind, pr in verified_prs:
        classification = classify_join(repository, start_verified, (repo, number), True, kind)
        if classification in ("probable", "ambiguous"):
            candidate = {"repository": repo, "pr_number": number, "pr_head_sha": pr.get("head", {}).get("sha"),
                "pr_merged_at": pr.get("merged_at"), "join": classification,
                "evidence": "explicit_pr_url_in_redacted_transcript_and_github_verified"}
            (probable if classification == "probable" else ambiguous).append(candidate)
    if not verification_complete and (probable or ambiguous):
        return {"repository": repository, "join": "ambiguous", "pr_candidates": probable + ambiguous,
            "evidence": "pr_verification_budget_exhausted"}
    if len(probable) == 1:
        return probable[0]
    if probable or ambiguous:
        return {"repository": repository, "join": "ambiguous", "pr_candidates": probable + ambiguous,
            "evidence": "multiple_or_mismatched_verified_pr_references"}
    return {"repository": repository, "join": "exact_start_only" if start_verified else "unavailable",
        "evidence": "verified_start_commit" if start_verified else "insufficient_git_context"}


def within_remote_budget(candidates, used, maximum):
    return len(candidates) <= maximum - used


def session_candidates(db, selected_sessions, max_text_events=2000000):
    contexts = collections.defaultdict(list)
    prs = collections.defaultdict(set)
    count = 0
    truncated = False
    for key in sorted(selected_sessions):
        rows = db.execute("""SELECT event_type,event_json FROM events
            WHERE organization_id=? AND source_id=? AND session_id=?
            AND event_type IN ('session_context','provider_output','user_input')
            ORDER BY occurred_at,event_id""", key)
        for kind, blob in rows:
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
            else:
                truncated = True
    return contexts, prs, count, truncated


def enrich(data_dir, mapping_file=None, max_remote_commits=100, max_remote_prs=100):
    data_dir = Path(data_dir).resolve()
    for stale in ("github_quality.json", "github_outcomes.json", "analysis_complete.json"):
        (data_dir / stale).unlink(missing_ok=True)
    mapping = json.loads(Path(mapping_file).read_text()) if mapping_file else {}
    if any(repo not in TARGETS for repo in mapping.values()):
        raise ValueError("mapping contains an out-of-scope repository")
    sessions = [json.loads(line) for line in (data_dir / "datasets" / "sessions.jsonl").open()]
    db = sqlite3.connect(f"file:{data_dir / 'telemetry_compact.sqlite'}?mode=ro", uri=True)
    selected = {(s["organization_id"], s["source_id"], s["session_id"]) for s in sessions}
    contexts, prs, scanned, truncated = session_candidates(db, selected)
    db.close()
    results = []
    remote_checks = 0
    pr_cache = {}
    for session in sessions:
        key = session["organization_id"], session["source_id"], session["session_id"]
        choices = {(x.get("repository_ref"), x.get("start_commit"), x.get("branch")) for x in contexts.get(key, [])}
        if len(choices) == 1:
            ref, commit, branch = next(iter(choices))
        else:
            ref = commit = branch = None
        repository = mapping.get(ref)
        verified = False
        if commit:
            candidates = [repository] if repository else sorted(TARGETS)
            if within_remote_budget(candidates, remote_checks, max_remote_commits):
                match = verified_start_commit(commit, candidates)
                remote_checks += len(candidates)
                if match:
                    repository, verified = match, True
        verified_prs = []
        skipped_pr_references = 0
        for repo, number, kind in sorted(prs.get(key, [])):
            if (repo, number) not in pr_cache and len(pr_cache) < max_remote_prs:
                pr_cache[(repo, number)] = gh_get(f"repos/{repo}/pulls/{number}")
            if (repo, number) not in pr_cache:
                skipped_pr_references += 1
                continue
            pr = pr_cache.get((repo, number))
            if pr and pr.get("number") == number:
                verified_prs.append((repo, number, kind, pr))
        best = select_pr_candidate(repository, verified, verified_prs,
            verification_complete=skipped_pr_references == 0)
        results.append({"organization_id": key[0], "source_id": key[1],
            "session_id": key[2], "repository_ref": ref, "start_commit": commit,
            "start_verified": verified, "branch": branch,
            "skipped_pr_references": skipped_pr_references, **best})
    target = data_dir / "datasets" / "github_associations.jsonl"
    staging = target.with_name(target.name + ".part")
    with staging.open("w", encoding="utf-8") as out:
        os.chmod(staging, 0o600)
        for row in results:
            out.write(json.dumps(row, separators=(",", ":")) + "\n")
    staging.replace(target)
    association_sha256 = hashlib.sha256(target.read_bytes()).hexdigest()
    analysis_quality = json.loads((data_dir / "quality.json").read_text())
    summary = {"sessions": len(results), "joins": dict(collections.Counter(row["join"] for row in results)),
        "manifest_generation": json.loads((data_dir / "ballast-telemetry-manifest.json").read_text())["scan"].get("generation") or 0,
        "event_window_start": analysis_quality["event_window_start"],
        "event_window_end": analysis_quality["event_window_end"],
        "contexts_with_commit": sum(bool(row["start_commit"]) for row in results),
        "remote_commit_checks": remote_checks, "text_events_scanned": scanned,
        "verified_pr_identifiers": sum(bool(pr and pr.get("number") == number)
            for (_, number), pr in pr_cache.items()), "pr_lookups_attempted": len(pr_cache),
        "association_sha256": association_sha256,
        "pr_verification_truncated_sessions": sum(bool(row["skipped_pr_references"]) for row in results),
        "text_scan_truncated": truncated}
    quality_path = data_dir / "github_quality.json"
    quality_path.write_text(json.dumps(summary, indent=2))
    os.chmod(quality_path, 0o600)
    return summary


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", required=True)
    parser.add_argument("--mapping-file")
    parser.add_argument("--max-remote-commits", type=int, default=100)
    parser.add_argument("--max-remote-prs", type=int, default=100)
    args = parser.parse_args()
    print(json.dumps(enrich(args.data_dir, args.mapping_file, args.max_remote_commits, args.max_remote_prs)))


if __name__ == "__main__":
    main()
