#!/usr/bin/env python3
"""Inspect or explicitly prune complete private telemetry analysis runs."""

import argparse
import datetime as dt
import json
import os
from pathlib import Path
import shutil


def eligible_runs(base_dir, retention_days, current_dir, now=None):
    base = Path(base_dir).expanduser().resolve()
    current = Path(current_dir).expanduser().resolve()
    if not base.is_dir() or not current.is_relative_to(base):
        raise ValueError("current data directory must be inside the application data directory")
    if retention_days < 1:
        raise ValueError("retention days must be positive")
    now = now or dt.datetime.now(dt.timezone.utc)
    cutoff = now - dt.timedelta(days=retention_days)
    result = []
    for path in base.iterdir():
        if path.is_symlink() or not path.is_dir() or path.resolve() == current:
            continue
        if not path.name.startswith("ballast-telemetry-"):
            continue
        manifest = path / "ballast-telemetry-manifest.json"
        if not manifest.is_file() or manifest.is_symlink():
            continue
        data = json.loads(manifest.read_text())
        if not data.get("scan", {}).get("complete"):
            continue  # preserve interrupted runs and resumable checkpoints
        completed = data["scan"].get("completed_at")
        when = dt.datetime.fromisoformat(completed.replace("Z", "+00:00")) if completed else dt.datetime.fromtimestamp(manifest.stat().st_mtime, dt.timezone.utc)
        if when < cutoff:
            result.append(path)
    return sorted(result)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-dir", default=str(Path.home() / ".local/share/bridgectl"))
    parser.add_argument("--current-data-dir", required=True)
    parser.add_argument("--retain-days", type=int, required=True)
    parser.add_argument("--apply", action="store_true", help="delete eligible old complete runs; default is dry-run")
    args = parser.parse_args()
    os.umask(0o077)
    candidates = eligible_runs(args.base_dir, args.retain_days, args.current_data_dir)
    if args.apply:
        for path in candidates:
            shutil.rmtree(path)
    print(json.dumps({"mode": "applied" if args.apply else "dry_run", "eligible_run_count": len(candidates),
        "eligible_run_names": [p.name for p in candidates]}))


if __name__ == "__main__":
    main()
