#!/usr/bin/env python3
"""Repeat the local, read-only telemetry analysis for production, development, or both."""

import argparse
import json
import os
from pathlib import Path
import subprocess

from telemetry_history import BUCKET, SITE, SITES, UUID, atomic_json, aws_json, checked_directory
from telemetry_environment_report import generate


def discover_development_organizations(profile):
    """List only organization directories beneath the explicitly authorized DEV site."""
    prefix = "bridge.orchael.dev/"
    token = None
    orgs = set()
    while True:
        args = ["list-objects-v2", "--bucket", BUCKET, "--prefix", prefix,
            "--delimiter", "/", "--max-keys", "1000", "--no-paginate"]
        if token:
            args += ["--continuation-token", token]
        page = aws_json(profile, *args)
        for entry in page.get("CommonPrefixes", []):
            scoped = entry["Prefix"]
            if not scoped.startswith(prefix) or not scoped.endswith("/"):
                raise ValueError("unexpected development organization prefix")
            org = scoped[len(prefix):-1]
            if not UUID.fullmatch(org):
                raise ValueError("unexpected development organization identifier")
            orgs.add(org)
        if not page.get("IsTruncated"):
            return sorted(orgs)
        next_token = page.get("NextContinuationToken")
        if not next_token or next_token == token:
            raise ValueError("development organization listing did not advance")
        token = next_token


def run_stage(script, args, env=None):
    command = ["python3", "-B", str(Path(__file__).with_name(script)), *args]
    child_env = dict(os.environ if env is None else env)
    child_env.pop("GITHUB_TOKEN", None)  # use the established gh login, not an unrelated process token
    try:
        result = subprocess.run(command, capture_output=True, text=True, check=False,
            env=child_env, timeout=3600)
    except subprocess.TimeoutExpired:
        raise RuntimeError(f"{script} timed out after one hour") from None
    if result.returncode:
        # Diagnostics stay beside the private cache; raw excerpts never enter terminal logs.
        if "--data-dir" in args:
            data_dir = Path(args[args.index("--data-dir") + 1])
            atomic_json(data_dir / "stage-error.json", {"stage": script,
                "exit_status": result.returncode, "stderr": result.stderr[:4000]})
        raise RuntimeError(f"{script} failed with exit status {result.returncode}")
    if "--data-dir" in args:
        (Path(args[args.index("--data-dir") + 1]) / "stage-error.json").unlink(missing_ok=True)
    return json.loads(result.stdout.strip().splitlines()[-1]) if result.stdout.strip() else {}


def run_scope(data_dir, site, org, profile, since, until, bridge_checker,
              max_remote_commits, max_remote_prs):
    args = ["--site", site, "--organization-id", org, "--profile", profile,
        "--data-dir", str(data_dir), "--since", since, "--until", until, "--all-objects"]
    if bridge_checker:
        args += ["--bridge-checker", bridge_checker]
    run_stage("telemetry_history.py", ["weekly", *args])
    run_stage("telemetry_questions.py", ["--data-dir", str(data_dir)])
    review = data_dir / "classifier-review"
    if not (review / "labels.jsonl").exists():
        run_stage("telemetry_evaluation.py", ["sample", "--data-dir", str(data_dir)])
    run_stage("telemetry_github.py", ["--data-dir", str(data_dir),
        "--max-remote-commits", str(max_remote_commits), "--max-remote-prs", str(max_remote_prs)])
    run_stage("telemetry_github_outcomes.py", ["--data-dir", str(data_dir)])
    run_stage("telemetry_reports.py", ["--data-dir", str(data_dir)])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--environment", choices=("production", "development", "both"), required=True)
    parser.add_argument("--production-organization-id")
    parser.add_argument("--production-data-dir")
    parser.add_argument("--all-development-organizations", action="store_true",
        help="explicit authorization to discover and read every organization under bridge.orchael.dev/")
    parser.add_argument("--data-root", required=True, help="restricted local directory outside Git")
    parser.add_argument("--profile", required=True)
    parser.add_argument("--since", required=True, help="timezone-aware event-window start")
    parser.add_argument("--until", required=True, help="timezone-aware event-window end")
    parser.add_argument("--bridge-checker")
    parser.add_argument("--max-remote-commits", type=int, default=300)
    parser.add_argument("--max-remote-prs", type=int, default=100)
    args = parser.parse_args()
    os.umask(0o077)
    root = checked_directory(args.data_root)
    use_prod = args.environment in ("production", "both")
    use_dev = args.environment in ("development", "both")
    if use_prod and (not args.production_data_dir or not args.production_organization_id
            or not UUID.fullmatch(args.production_organization_id)):
        parser.error("production requires its authorized organization ID and data directory")
    if use_dev and not args.all_development_organizations:
        parser.error("development discovery requires --all-development-organizations")
    production_dir = checked_directory(args.production_data_dir) if use_prod else None
    if use_prod:
        run_scope(production_dir, SITE, args.production_organization_id, args.profile,
            args.since, args.until, args.bridge_checker, args.max_remote_commits, args.max_remote_prs)
        print("production analysis complete", flush=True)
    inventory = root / "development-organizations.json"
    development_root = root / "development"
    if use_dev:
        orgs = discover_development_organizations(args.profile)
        if not orgs:
            raise ValueError("no authorized development organization prefixes found")
        atomic_json(inventory, orgs)
        for index, org in enumerate(orgs):
            data_dir = checked_directory(development_root / org)
            run_scope(data_dir, SITES[1], org, args.profile, args.since, args.until,
                args.bridge_checker, args.max_remote_commits, args.max_remote_prs)
            print(f"development organization {index + 1}/{len(orgs)} analysis complete", flush=True)
    result = generate(production_dir, development_root if use_dev else None,
        inventory if use_dev else None, root / "reports")
    print(json.dumps({"environment": args.environment,
        "production_objects": result["production"]["objects"] if result["production"] else None,
        "development_objects": result["development"]["objects"] if result["development"] else None}))


if __name__ == "__main__":
    main()
