#!/usr/bin/env python3
"""Aggregate verified local Bridge site reports without mixing raw tenant records."""

import argparse
import collections
import hashlib
import json
import os
from pathlib import Path

from telemetry_history import UUID, checked_directory, decoded_object, manifest_site, object_path, atomic_json


def rows(path):
    with path.open(encoding="utf-8") as stream:
        for line in stream:
            if line.strip():
                yield json.loads(line)


def read_scope(data_dir, expected_site, expected_window=None):
    data_dir = Path(data_dir).expanduser().resolve()
    manifest = json.loads((data_dir / "ballast-telemetry-manifest.json").read_text())
    org = manifest["organization_id"]
    if manifest_site(manifest, org) != expected_site or not manifest["scan"]["complete"]:
        raise ValueError("site scope or manifest listing is incomplete")
    quality = json.loads((data_dir / "quality.json").read_text())
    logical = json.loads((data_dir / "logical_question_quality.json").read_text())
    marker = json.loads((data_dir / "analysis_complete.json").read_text())
    window = (quality["event_window_start"], quality["event_window_end"])
    if expected_window is not None and window != expected_window:
        raise ValueError("production and development event windows differ")
    if (marker.get("status") != "complete"
            or marker.get("manifest_generation") != (manifest["scan"].get("generation") or 0)
            or (marker.get("window_start"), marker.get("window_end")) != window
            or not quality["full_archive_cached"] or quality["objects_cached"] != len(manifest["objects"])
            or quality["manifest_generation"] != (manifest["scan"].get("generation") or 0)
            or any(logical.get(k) != quality[k] for k in ("manifest_generation", "event_window_start", "event_window_end"))):
        raise ValueError("scope is incomplete or has stale analysis stages")
    sessions = list(rows(data_dir / "datasets" / "sessions.jsonl"))
    if len(sessions) != quality["sessions_in_event_window"]:
        raise ValueError("session dataset does not match scope quality")
    github = json.loads((data_dir / "github_quality.json").read_text())
    association_path = data_dir / "datasets" / "github_associations.jsonl"
    if (github.get("association_sha256") != hashlib.sha256(association_path.read_bytes()).hexdigest()
            or github.get("sessions") != len(sessions)
            or sum(github.get("joins", {}).values()) != len(sessions)
            or any(github.get(k) != quality[k] for k in
                ("manifest_generation", "event_window_start", "event_window_end"))):
        raise ValueError("GitHub association stage does not match selected scope")
    collector = collections.Counter()
    inventory_path = data_dir / "collector_inventory.json"
    prior_inventory = json.loads(inventory_path.read_text()) if inventory_path.exists() else {}
    current_inventory = {}
    for key, item in manifest["objects"].items():
        object_file = object_path(data_dir, key, org, expected_site)
        if not object_file.is_file() or object_file.stat().st_size != item["size"]:
            raise ValueError("cached object is missing or differs from the manifest")
        cached = prior_inventory.get(key)
        if isinstance(cached, dict) and cached.get("checksum") == item["checksum"]:
            name, version = cached["name"], cached["version"]
        else:
            document = decoded_object(object_file, item["checksum"])
            metadata = document.get("collector") or {}
            name, version = str(metadata.get("name") or "unknown"), str(metadata.get("version") or "unknown")
        collector[(name, version)] += 1
        current_inventory[key] = {"checksum": item["checksum"], "name": name, "version": version}
    atomic_json(inventory_path, current_inventory)
    text_policy = collections.Counter(str(s.get("include_redacted_text")) for s in sessions)
    capture_policy = collections.Counter(json.dumps(s.get("capture_policy"), sort_keys=True) for s in sessions)
    provider_sessions = collections.Counter(p for s in sessions for p in s.get("providers", []))
    return {"site": expected_site, "window": window, "objects": len(manifest["objects"]),
        "compressed_bytes": sum(x["size"] for x in manifest["objects"].values()),
        "sessions": len(sessions), "strict_events": quality["strict_window"]["events"],
        "raw_questions": quality["strict_window"]["event_types"].get("question", 0),
        "raw_answers": quality["strict_window"]["event_types"].get("answer", 0),
        "logical_questions": logical["logical_questions_strict_window"],
        "duplicate_observations": logical["duplicate_observations_strict_window"],
        "terminal_supported_duplicates": logical["duplicate_observations_terminal_supported_strict_window"],
        "correlated_answers": logical["answered_strict_first_question_window"],
        "completeness": quality["completeness"],
        "github_joins": github["joins"],
        "github_text_scan_truncated": github.get("text_scan_truncated", True),
        "provider_sessions": dict(provider_sessions),
        "collector_versions_by_object": {f"{name} {version}": count for (name, version), count in sorted(collector.items())},
        "session_text_policy": dict(text_policy), "session_capture_policy": dict(capture_policy),
        "synthetic_or_debug_session_count": None,
        "synthetic_classification_limitation": "No verified session-purpose field; development sessions are excluded from normal engineering effectiveness estimates."}


def total(scopes, site):
    fields = ("objects", "compressed_bytes", "sessions", "strict_events", "raw_questions",
        "raw_answers", "logical_questions", "duplicate_observations",
        "terminal_supported_duplicates", "correlated_answers")
    merged = {field: sum(s[field] for s in scopes) for field in fields}
    merged["completeness"] = {status: sum(s["completeness"].get(status, 0) for s in scopes)
        for status in ("complete", "incomplete", "open", "unverified")}
    merged["github_joins"] = dict(sum((collections.Counter(s["github_joins"])
        for s in scopes), collections.Counter()))
    merged["github_text_scan_truncated"] = any(s["github_text_scan_truncated"] for s in scopes)
    merged["site"] = site
    merged["organizations"] = len(scopes)
    merged["collector_versions_by_object"] = dict(sum((collections.Counter(s["collector_versions_by_object"])
        for s in scopes), collections.Counter()))
    merged["session_text_policy"] = dict(sum((collections.Counter(s["session_text_policy"])
        for s in scopes), collections.Counter()))
    merged["session_capture_policy"] = dict(sum((collections.Counter(s["session_capture_policy"])
        for s in scopes), collections.Counter()))
    return merged


def generate(production_dir, development_root, inventory_path, output_dir):
    production = read_scope(production_dir, "bridge.orchael.com") if production_dir else None
    orgs = json.loads(Path(inventory_path).read_text()) if development_root and inventory_path else []
    if development_root and (not isinstance(orgs, list) or not orgs
            or any(not isinstance(org, str) or not UUID.fullmatch(org) for org in orgs)
            or len(orgs) != len(set(orgs))):
        raise ValueError("development organization inventory is empty or duplicated")
    development = [read_scope(Path(development_root) / org, "bridge.orchael.dev",
        production["window"] if production else None) for org in orgs]
    if not production and not development:
        raise ValueError("select at least one analyzed environment")
    window = production["window"] if production else development[0]["window"]
    if any(scope["window"] != window for scope in development):
        raise ValueError("development event windows differ")
    prod_total = total([production], "bridge.orchael.com") if production else None
    dev_total = total(development, "bridge.orchael.dev") if development else None
    combined = total([production, *development], "combined") if production and development else None
    output = checked_directory(output_dir)
    result = {"window": window, "production": prod_total,
        "development": dev_total, "combined": combined,
        "development_scope_count": len(development),
        "classifier_accuracy": None,
        "exact_session_to_pr_outcomes": (combined or prod_total or dev_total)["github_joins"].get("exact_outcome", 0),
        "limitations": ["Development site is a separate cohort; synthetic/debug purpose is not reliably tagged.",
            "Combined counts are additive observations, not a common engineering effectiveness rate.",
            "Classifier scores require human labels for each site and organization."]}
    atomic_json(output / "environment-comparison.json", result)
    def summary(name, row):
        return (f"## {name}\n\nObjects: {row['objects']:,}; sessions: {row['sessions']:,}; strict-window events: "
            f"{row['strict_events']:,}. Complete/incomplete/open/unverified: {row['completeness']}. "
            f"Raw questions: {row['raw_questions']:,}; logical candidates: {row['logical_questions']:,}; "
            f"grouped duplicates: {row['duplicate_observations']:,}; raw answers: {row['raw_answers']:,}; "
            f"correlated logical answers: {row['correlated_answers']:,}. "
            f"GitHub association classes: {row['github_joins']}; text scan truncated: "
            f"{row['github_text_scan_truncated']}.\n\n"
            f"Collector versions by object: {row['collector_versions_by_object']}. "
            f"Session redacted-text policy: {row['session_text_policy']}. "
            f"Session capture policy: {row['session_capture_policy']}.\n\n")
    for name, row, filename in (("Production", prod_total, "production-report.md"),
                                ("Development", dev_total, "development-report.md"),
                                ("Combined", combined, "combined-report.md")):
        if row is None:
            (output / filename).unlink(missing_ok=True)
            continue
        text = (f"# {name} Bridge telemetry\n\nEvent window: {window[0]} to {window[1]}. "
            "This report contains aggregate metadata only.\n\n" + summary(name, row) +
            "Development sessions are not presumed to be normal engineering work. Synthetic and debugging purpose is unverified without explicit task metadata or human review. Classifier accuracy remains unmeasured without human labels.\n")
        path = output / filename
        path.write_text(text)
        os.chmod(path, 0o600)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--production-data-dir")
    parser.add_argument("--development-root")
    parser.add_argument("--development-org-inventory")
    parser.add_argument("--output-dir", required=True)
    args = parser.parse_args()
    os.umask(0o077)
    result = generate(args.production_data_dir, args.development_root,
        args.development_org_inventory, args.output_dir)
    print(json.dumps({"production_objects": result["production"]["objects"] if result["production"] else None,
        "development_objects": result["development"]["objects"] if result["development"] else None,
        "combined_strict_events": result["combined"]["strict_events"] if result["combined"] else None}))


if __name__ == "__main__":
    main()
