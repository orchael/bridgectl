#!/usr/bin/env python3
"""Read-only, organization-scoped Bridge telemetry archive analysis.

All output, including conversation-bearing SQLite/JSONL files, stays in --data-dir.
Requires the AWS CLI and an existing authorized profile. No credentials are read.
"""

import argparse
import base64
import binascii
import collections
import datetime as dt
import gzip
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import sys
import tempfile
import zlib

BUCKET = "orchael-bridge-telemetry-819363892004"
REGION = "us-east-1"
SITE = "bridge.orchael.com"
SITES = (SITE, "bridge.orchael.dev")
MAX_DECODED = 1 << 20
MAX_FRAGMENT = 16 << 20
UUID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\Z")
OBJECT_NAME = re.compile(r"[0-9a-f]{64}\.json(?:\.gz)?\Z")


def checked_directory(path):
    path = Path(path).expanduser().resolve()
    if path == Path("/") or any(
        (p / ".git").is_file() or (p / ".git" / "HEAD").is_file()
        for p in (path, *path.parents)
    ):
        raise ValueError("data directory must be outside Git repositories")
    path.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(path, 0o700)
    return path


def atomic_json(path, value):
    staging = path.with_name(path.name + ".part")
    with open(staging, "w", encoding="utf-8") as stream:
        os.chmod(staging, 0o600)
        json.dump(value, stream, separators=(",", ":"), sort_keys=True)
        stream.flush()
        os.fsync(stream.fileno())
    staging.replace(path)


def aws_json(profile, *args):
    cmd = ["aws", "s3api", *args, "--region", REGION, "--profile", profile, "--output", "json"]
    result = subprocess.run(cmd, capture_output=True, text=True, check=False, timeout=300)
    if result.returncode:
        raise RuntimeError(f"AWS read failed ({result.returncode}): {result.stderr.strip()[:400]}")
    return json.loads(result.stdout)


def object_identity(key, organization, site=SITE):
    if site not in SITES:
        raise ValueError("unsupported Bridge telemetry site")
    prefix = f"{site}/{organization}/"
    if not key.startswith(prefix):
        raise ValueError("object outside authorized organization prefix")
    parts = key[len(prefix):].split("/")
    if len(parts) != 3 or not UUID.fullmatch(parts[0]) or not parts[1] or not OBJECT_NAME.fullmatch(parts[2]):
        raise ValueError("unexpected telemetry object key")
    return parts[0], parts[1], parts[2].split(".")[0]


def empty_manifest(organization, site=SITE):
    if site not in SITES:
        raise ValueError("unsupported Bridge telemetry site")
    return {"schema_version": 1, "bucket": BUCKET, "region": REGION,
            "organization_id": organization, "prefix": f"{site}/{organization}/",
            "scan": {"continuation_token": None, "complete": False, "pages": 0}, "objects": {}}


def load_manifest(path, organization, site=SITE):
    if not path.exists():
        return empty_manifest(organization, site)
    data = json.loads(path.read_text())
    if (data.get("organization_id") != organization or data.get("bucket") != BUCKET
            or data.get("prefix") != f"{site}/{organization}/"):
        raise ValueError("manifest scope differs from selected organization")
    return data


def manifest_site(manifest, organization):
    site = manifest["prefix"].split("/", 1)[0]
    if site not in SITES or manifest["prefix"] != f"{site}/{organization}/":
        raise ValueError("manifest scope differs from selected organization")
    return site


def sync_manifest(data_dir, organization, profile, max_pages=0, site=SITE):
    path = data_dir / "ballast-telemetry-manifest.json"
    manifest = load_manifest(path, organization, site)
    scan = manifest["scan"]
    # A finished scan starts again from the beginning to discover late uploads.
    if scan["complete"]:
        scan.update(continuation_token=None, complete=False, pages=0,
            generation=scan.get("generation", 0) + 1)
    else:
        scan.setdefault("generation", 1)
    pages = 0
    while True:
        args = ["list-objects-v2", "--bucket", BUCKET, "--prefix", manifest["prefix"],
                "--max-keys", "1000", "--no-paginate"]
        if scan["continuation_token"]:
            args += ["--continuation-token", scan["continuation_token"]]
        page = aws_json(profile, *args)
        for item in page.get("Contents", []):
            key = item["Key"]
            source, segment, checksum = object_identity(key, organization, site)
            old = manifest["objects"].get(key, {})
            etag = item.get("ETag", "").strip('"')
            if old and (old["size"] != item["Size"] or old.get("etag") != etag):
                raise ValueError("immutable telemetry key changed")
            manifest["objects"][key] = {**old, "key": key, "source_id": source,
                "segment_id": segment, "checksum": checksum, "size": item["Size"],
                "last_modified": item["LastModified"], "etag": etag,
                "seen_generation": scan["generation"]}
        pages += 1
        scan["pages"] += 1
        scan["continuation_token"] = page.get("NextContinuationToken")
        scan["complete"] = not bool(page.get("IsTruncated"))
        scan["last_page_at"] = dt.datetime.now(dt.timezone.utc).isoformat()
        if scan["complete"]:
            scan["completed_at"] = scan["last_page_at"]
            # A fully enumerated scan is the current production inventory.
            # Retained local copies can remain cached, but expired S3 keys do
            # not inflate the current manifest or completeness denominator.
            manifest["objects"] = {key: value for key, value in manifest["objects"].items()
                if value.get("seen_generation") == scan["generation"]}
        atomic_json(path, manifest)
        if scan["complete"] or (max_pages and pages >= max_pages):
            return manifest


def object_path(data_dir, key, organization, site=SITE):
    object_identity(key, organization, site)
    path = data_dir / "objects" / key
    if not path.resolve().is_relative_to((data_dir / "objects").resolve()):
        raise ValueError("unsafe object path")
    return path


def decoded_object(path, expected_checksum):
    with (gzip.open(path, "rb") if ".json.gz" in path.name else open(path, "rb")) as stream:
        raw = stream.read(MAX_DECODED + 1)
    if len(raw) > MAX_DECODED or hashlib.sha256(raw).hexdigest() != expected_checksum:
        raise ValueError("object checksum or size mismatch")
    doc = json.loads(raw)
    if not isinstance(doc, dict) or not isinstance(doc.get("events"), list):
        raise ValueError("invalid segment structure")
    return doc


def download_object(data_dir, organization, profile, item, site=SITE):
    key = item["key"]
    final = object_path(data_dir, key, organization, site)
    final.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(final.parent, 0o700)
    if final.exists() and final.stat().st_size == item["size"]:
        decoded_object(final, item["checksum"])
        return False
    part = final.with_name(final.name + ".part")
    offset = part.stat().st_size if part.exists() else 0
    if offset > item["size"]:
        raise ValueError("partial object larger than S3 metadata")
    if offset < item["size"]:
        args = ["get-object", "--bucket", BUCKET, "--key", key]
        if offset:
            args += ["--range", f"bytes={offset}-"]
        if item.get("etag"):
            args += ["--if-match", item["etag"]]
        # AWS CLI writes the requested range to a temporary file. Append only
        # after the request succeeds, so a failed network call preserves progress.
        chunk = final.with_name(final.name + ".chunk")
        try:
            aws_json(profile, *args, str(chunk))
            with open(part, "ab") as dst, open(chunk, "rb") as src:
                os.chmod(part, 0o600)
                while block := src.read(1 << 20):
                    dst.write(block)
        finally:
            chunk.unlink(missing_ok=True)
    if part.stat().st_size != item["size"]:
        raise ValueError("downloaded object size differs from listing")
    decoded_object(part, item["checksum"])
    part.replace(final)
    return True


def download_manifest(manifest, data_dir, organization, profile, since=None, until=None,
                      all_objects=False, max_objects=0):
    site = manifest_site(manifest, organization)
    if not manifest["scan"]["complete"]:
        raise ValueError("finish metadata pagination before selecting downloads")
    count = 0
    for key, item in sorted(manifest["objects"].items()):
        modified = dt.datetime.fromisoformat(item["last_modified"].replace("Z", "+00:00"))
        if not all_objects and (modified < since or modified > until):
            continue
        if max_objects and count >= max_objects:
            break
        download_object(data_dir, organization, profile, item, site)
        count += 1
    return count


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()


def iter_archive_events(manifest, data_dir, organization):
    site = manifest_site(manifest, organization)
    with tempfile.TemporaryDirectory(prefix="bridge-fragments-", dir=data_dir) as scratch:
        fragments = sqlite3.connect(Path(scratch) / "fragments.sqlite")
        fragments.executescript("""
        CREATE TABLE groups (source TEXT, digest TEXT, count INTEGER, bad INTEGER DEFAULT 0,
          PRIMARY KEY (source,digest));
        CREATE TABLE chunks (source TEXT, digest TEXT, idx INTEGER, data BLOB,
          PRIMARY KEY (source,digest,idx));
        """)
        try:
            for key, item in sorted(manifest["objects"].items()):
                path = object_path(data_dir, key, organization, site)
                if not path.exists():
                    continue
                segment = decoded_object(path, item["checksum"])
                for event in segment["events"]:
                    if event.get("event_type") != "telemetry_fragment":
                        yield item, event
                        continue
                    f = event.get("payload", {}).get("fragment", {})
                    digest, index, count = f.get("sha256"), f.get("index"), f.get("count")
                    if (not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest)
                            or type(index) is not int or type(count) is not int or not 0 <= index < count <= 128
                            or f.get("encoding") != "base64-json" or not isinstance(f.get("data"), str)):
                        raise ValueError("invalid telemetry fragment")
                    try:
                        data = base64.b64decode(f["data"], validate=True)
                    except (binascii.Error, ValueError):
                        raise ValueError("invalid telemetry fragment encoding") from None
                    source = item["source_id"]
                    group = fragments.execute("SELECT count FROM groups WHERE source=? AND digest=?",
                        (source, digest)).fetchone()
                    if group is None:
                        fragments.execute("INSERT INTO groups(source,digest,count) VALUES (?,?,?)",
                            (source, digest, count))
                    elif group[0] != count:
                        fragments.execute("UPDATE groups SET bad=1 WHERE source=? AND digest=?", (source, digest))
                    if len(data) > MAX_FRAGMENT:
                        fragments.execute("UPDATE groups SET bad=1 WHERE source=? AND digest=?", (source, digest))
                        continue
                    existing = fragments.execute("SELECT data FROM chunks WHERE source=? AND digest=? AND idx=?",
                        (source, digest, index)).fetchone()
                    if existing is None:
                        fragments.execute("INSERT INTO chunks VALUES (?,?,?,?)", (source, digest, index, data))
                    elif existing[0] != data:
                        fragments.execute("UPDATE groups SET bad=1 WHERE source=? AND digest=?", (source, digest))
            for source, digest, count, bad in fragments.execute("SELECT source,digest,count,bad FROM groups ORDER BY source,digest"):
                parts, size, expected = [], 0, 0
                for idx, data in fragments.execute("SELECT idx,data FROM chunks WHERE source=? AND digest=? ORDER BY idx",
                        (source, digest)):
                    if idx != expected:
                        bad = 1
                    expected += 1
                    size += len(data)
                    if size > MAX_FRAGMENT:
                        bad = 1
                        break
                    parts.append(data)
                event = None
                if not bad and expected == count:
                    raw = b"".join(parts)
                    if hashlib.sha256(raw).hexdigest() == digest:
                        event = json.loads(raw)
                        if event.get("event_type") == "telemetry_fragment":
                            event = None
                yield {"source_id": source, "key": None, "fragment_digest": digest}, event if event is not None else {"event_type": "broken_fragment"}
        finally:
            fragments.close()


def connect_db(path):
    db = sqlite3.connect(path)
    db.execute("PRAGMA journal_mode=WAL")
    db.executescript("""
    CREATE TABLE IF NOT EXISTS events (
      organization_id TEXT NOT NULL, source_id TEXT NOT NULL, session_id TEXT NOT NULL,
      event_id TEXT NOT NULL, occurred_at TEXT NOT NULL, event_type TEXT NOT NULL,
      sequence INTEGER, digest TEXT NOT NULL, object_key TEXT, event_json BLOB NOT NULL,
      PRIMARY KEY (organization_id, source_id, session_id, event_id));
    CREATE INDEX IF NOT EXISTS events_session_seq ON events (organization_id, source_id, session_id, sequence, occurred_at);
    CREATE TABLE IF NOT EXISTS conflicts (organization_id TEXT, source_id TEXT, session_id TEXT, event_id TEXT);
    CREATE TABLE IF NOT EXISTS indexed_objects (object_key TEXT PRIMARY KEY, checksum TEXT NOT NULL, source_id TEXT NOT NULL);
    CREATE TABLE IF NOT EXISTS fragment_observations (source_id TEXT NOT NULL, fragment_digest TEXT NOT NULL,
      PRIMARY KEY (source_id,fragment_digest));
    CREATE TABLE IF NOT EXISTS source_defects (source_id TEXT PRIMARY KEY, malformed_events INTEGER NOT NULL DEFAULT 0,
      broken_fragments INTEGER NOT NULL DEFAULT 0);
    """)
    return db


def build_index(manifest, data_dir, organization):
    site = manifest_site(manifest, organization)
    path = data_dir / "telemetry_compact.sqlite"
    db = connect_db(path)
    indexed_rows = {key: (checksum, source) for key, checksum, source in
        db.execute("SELECT object_key,checksum,source_id FROM indexed_objects")}
    indexed = {key: value[0] for key, value in indexed_rows.items()}
    observed_fragments = set(db.execute("SELECT source_id,fragment_digest FROM fragment_observations"))
    retained_keys = indexed.keys() - manifest["objects"].keys()
    retained_cached_count = sum(object_path(data_dir, key, organization, site).exists() for key in retained_keys)
    prior_path = data_dir / "index_quality.json"
    prior_counts = json.loads(prior_path.read_text()) if prior_path.exists() else {}
    existing_events = db.execute("SELECT COUNT(*) FROM events").fetchone()[0]
    if existing_events and not indexed:
        db.close()
        raise ValueError("legacy index has no object inventory; rebuild from the cached objects in a fresh private data directory")
    for key, item in manifest["objects"].items():
        if key in indexed and indexed[key] != item["checksum"]:
            raise ValueError("indexed object checksum changed")
    new_objects = {key: item for key, item in manifest["objects"].items()
        if key not in indexed and object_path(data_dir, key, organization, site).exists()}
    counters = collections.Counter()
    if not new_objects:
        return db, {**prior_counts, "events": existing_events, "new_events": 0, "new_objects": 0,
            "retained_cached_objects": retained_cached_count}
    contains_fragment = False
    for key, item in new_objects.items():
        segment = decoded_object(object_path(data_dir, key, organization, site), item["checksum"])
        if any(event.get("event_type") == "telemetry_fragment" for event in segment["events"]):
            contains_fragment = True
    scan_objects = {key: item for key, item in manifest["objects"].items()
        if object_path(data_dir, key, organization, site).exists()}
    if contains_fragment:
        for key in retained_keys:
            if not object_path(data_dir, key, organization, site).exists():
                raise ValueError("retained indexed object is unavailable for fragment rescan")
            checksum, source = indexed_rows[key]
            scan_objects[key] = {"key": key, "checksum": checksum, "source_id": source}
    scan = {"prefix": manifest["prefix"],
        "objects": scan_objects if contains_fragment else new_objects}
    if contains_fragment:
        db.execute("DELETE FROM source_defects")
    for item, event in iter_archive_events(scan, data_dir, organization):
        if event.get("event_type") == "broken_fragment":
            counters["broken_fragments"] += 1
            db.execute("INSERT INTO source_defects(source_id,broken_fragments) VALUES (?,1) ON CONFLICT(source_id) DO UPDATE SET broken_fragments=broken_fragments+1", (item["source_id"],))
            continue
        sid, eid, at = event.get("session_id"), event.get("event_id"), event.get("occurred_at")
        if not all(isinstance(x, str) and x for x in (sid, eid, at)):
            counters["malformed_events"] += 1
            db.execute("INSERT INTO source_defects(source_id,malformed_events) VALUES (?,1) ON CONFLICT(source_id) DO UPDATE SET malformed_events=malformed_events+1", (item["source_id"],))
            continue
        if item.get("key") not in new_objects and item.get("key") is not None:
            continue
        source = item["source_id"]
        fragment_identity = (source, item["fragment_digest"]) if item.get("fragment_digest") else None
        if fragment_identity in observed_fragments:
            continue
        payload = event.get("payload", {})
        sequence = payload.get("sequence")
        if type(sequence) is not int:
            sequence = None
        digest = hashlib.sha256(canonical(event)).hexdigest()
        row = (organization, source, sid, eid, at, event["event_type"], sequence,
               digest, item.get("key"), zlib.compress(json.dumps(event, separators=(",", ":"), ensure_ascii=False).encode(), 3))
        existing = db.execute("SELECT digest FROM events WHERE organization_id=? AND source_id=? AND session_id=? AND event_id=?", row[:4]).fetchone()
        if existing:
            counters["duplicates"] += 1
            if existing[0] != digest:
                counters["conflicts"] += 1
                db.execute("INSERT INTO conflicts VALUES (?,?,?,?)", row[:4])
            if fragment_identity:
                db.execute("INSERT INTO fragment_observations VALUES (?,?)", fragment_identity)
                observed_fragments.add(fragment_identity)
            continue
        db.execute("INSERT INTO events VALUES (?,?,?,?,?,?,?,?,?,?)", row)
        if fragment_identity:
            db.execute("INSERT INTO fragment_observations VALUES (?,?)", fragment_identity)
            observed_fragments.add(fragment_identity)
        counters["new_events"] += 1
    for key, item in new_objects.items():
        db.execute("INSERT INTO indexed_objects VALUES (?,?,?)", (key, item["checksum"], item["source_id"]))
    db.commit()
    os.chmod(path, 0o600)
    result = dict(prior_counts)
    for name in ("duplicates", "conflicts", "broken_fragments", "malformed_events"):
        result[name] = prior_counts.get(name, 0) + counters[name]
    if contains_fragment:
        result["broken_fragments"] = counters["broken_fragments"]
        result["malformed_events"] = counters["malformed_events"]
    result.update(events=existing_events + counters["new_events"], new_events=counters["new_events"],
        new_objects=len(new_objects), retained_cached_objects=retained_cached_count)
    return db, result


def write_jsonl(path, rows):
    staging = path.with_name(path.name + ".part")
    with open(staging, "w", encoding="utf-8") as out:
        os.chmod(staging, 0o600)
        for row in rows:
            out.write(json.dumps(row, separators=(",", ":"), ensure_ascii=False) + "\n")
    staging.replace(path)


def normalized_event(source, event):
    p = event.get("payload", {})
    result = {"schema_version": p.get("schema_version", event.get("schema_version", 2)),
              "timestamp": event["occurred_at"], "source_id": source,
              "session_id": event["session_id"], "provider": event.get("provider", ""),
              "kind": event["event_type"], "sequence": p.get("sequence", 0)}
    for field in ("direction", "stream", "class", "decision", "fingerprint", "text", "byte_count",
                  "redactions", "omitted_reason", "latency_ms", "context", "terminal", "completeness", "project_id"):
        if field in p:
            result[field] = p[field]
    return result


def summarize_session(events, full_archive):
    sequences, checkpoints = {}, []
    duplicate_sequence = 0
    unsequenced = 0
    omissions = 0
    for event in events:
        p = event.get("payload", {})
        if event["event_type"] == "telemetry_checkpoint" and isinstance(p.get("completeness"), dict):
            checkpoints.append(p["completeness"])
            continue
        n = p.get("sequence")
        if type(n) is int and n > 0:
            digest = hashlib.sha256(canonical(event)).hexdigest()
            if n in sequences and sequences[n] != digest:
                duplicate_sequence += 1
            sequences[n] = digest
            omissions += bool(p.get("omitted_reason"))
        else:
            unsequenced += 1
    checkpoint = max(checkpoints, key=lambda c: (c.get("attempted_events", 0), c.get("session_ended_observed", False)), default=None)
    last = max(max(sequences, default=0), (checkpoint or {}).get("last_sequence", 0))
    gaps = last - len([n for n in sequences if n <= last])
    loss = omissions + max((c.get("queue_dropped_events", 0) + c.get("sink_failed_events", 0) + c.get("omitted_events", 0) for c in checkpoints), default=0)
    if not full_archive:
        status = "unverified"
    elif gaps or loss or duplicate_sequence or unsequenced or (checkpoint and checkpoint.get("session_ended_observed") and (checkpoint.get("attempted_events") != len(sequences) or checkpoint.get("last_sequence") != last)):
        status = "incomplete"
    elif not checkpoint or not checkpoint.get("session_started_observed"):
        status = "unverified"
    elif not checkpoint.get("session_ended_observed"):
        status = "open"
    else:
        status = "complete"
    return status, gaps, checkpoint, duplicate_sequence


def export_datasets(manifest, db, data_dir, organization, since, until, checker_script=None):
    site = manifest_site(manifest, organization)
    dataset = data_dir / "datasets"
    dataset.mkdir(mode=0o700, exist_ok=True)
    os.chmod(dataset, 0o700)
    all_cached = manifest["scan"]["complete"] and all(
        object_path(data_dir, key, organization, site).exists() for key in manifest["objects"])
    checker = None
    if checker_script:
        spec = importlib.util.spec_from_file_location("bridge_telemetry_completeness", checker_script)
        if spec is None or spec.loader is None:
            raise ValueError("cannot load Bridge completeness checker")
        checker = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(checker)
    # All objects are necessary to establish whole-session completeness because
    # neither S3 keys nor the manifest contain session IDs before decoding.
    source_counts = collections.Counter(x["source_id"] for x in manifest["objects"].values())
    write_jsonl(dataset / "sources.jsonl", ({"organization_id": organization, "source_id": k, "objects": v} for k, v in sorted(source_counts.items())))
    write_jsonl(dataset / "objects.jsonl", ({**x, "organization_id": organization,
        "cached": object_path(data_dir, k, organization, site).exists()} for k, x in sorted(manifest["objects"].items())))
    kinds = ["session_context", "questions", "answers", "permission_requests", "command_observations", "completeness_checkpoints", "events"]
    streams = {}
    for name in kinds:
        path = dataset / f"{name}.jsonl.part"
        streams[name] = open(path, "w", encoding="utf-8")
        os.chmod(path, 0o600)
    counters = collections.Counter()
    def emit(name, row):
        streams[name].write(json.dumps(row, separators=(",", ":"), ensure_ascii=False) + "\n")
        counters[name] += 1
    sessions = []
    findings = []
    event_rows = db.execute("SELECT source_id,session_id,event_json FROM events ORDER BY source_id,session_id,COALESCE(sequence,0),occurred_at,event_id")
    current = None
    current_events = []
    all_in_window = collections.Counter()
    strict_counts = collections.Counter()
    strict_first = strict_last = None

    def finish(identity, events):
        if identity is None:
            return
        source, sid = identity
        times = [e["occurred_at"] for e in events]
        if not any(since <= dt.datetime.fromisoformat(t.replace("Z", "+00:00")) <= until for t in times):
            return
        status, gaps, checkpoint, seq_conflicts = summarize_session(events, all_cached)
        if checker:
            audit = checker.summarize(events)
            status = audit["status"] if all_cached else "unverified"
            gaps = sum(end - start + 1 for start, end in audit["missing_sequence_ranges"])
            checkpoint = audit["checkpoint"]
            seq_conflicts = audit["conflicts"]
        event_id_conflicts = db.execute("SELECT COUNT(*) FROM conflicts WHERE organization_id=? AND source_id=? AND session_id=?",
            (organization, source, sid)).fetchone()[0]
        source_defect = db.execute("SELECT malformed_events,broken_fragments FROM source_defects WHERE source_id=?",
            (source,)).fetchone()
        if event_id_conflicts:
            status = "incomplete"
            seq_conflicts += event_id_conflicts
        if source_defect and sum(source_defect):
            status = "unverified"  # a malformed/fragmented event cannot be assigned safely
        providers = sorted({e.get("provider", "") for e in events if e.get("provider")})
        starts = [e["occurred_at"] for e in events if e["event_type"] == "session_started"]
        ends = [e["occurred_at"] for e in events if e["event_type"] == "session_ended"]
        chronological = lambda value: dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
        sessions.append({"organization_id": organization, "source_id": source, "session_id": sid,
            "status": status, "first_event_at": min(times, key=chronological),
            "last_event_at": max(times, key=chronological),
            "started_at": min(starts, key=chronological) if starts else None,
            "ended_at": max(ends, key=chronological) if ends else None,
            "providers": providers, "events": len(events), "missing_sequence_count": gaps,
            "sequence_conflicts": seq_conflicts, "capture_policy": (checkpoint or {}).get("capture_kinds"),
            "source_defects": {"malformed_events": source_defect[0], "broken_fragments": source_defect[1]} if source_defect else None,
            "include_redacted_text": (checkpoint or {}).get("include_redacted_text")})
        all_in_window[status] += 1
        if gaps or seq_conflicts:
            findings.append({"organization_id": organization, "source_id": source, "session_id": sid,
                "type": "capture_quality", "missing_sequences": gaps, "sequence_conflicts": seq_conflicts,
                "confidence": "direct"})
        for e in events:
            n = normalized_event(source, e)
            emit("events", {"organization_id": organization, **n})
            base = {"organization_id": organization, "source_id": source, "session_id": sid,
                    "event_id": e["event_id"], "occurred_at": e["occurred_at"]}
            kind, p = e["event_type"], e.get("payload", {})
            if kind == "session_context":
                emit("session_context", {**base, **p.get("context", {})})
            if kind == "telemetry_checkpoint":
                emit("completeness_checkpoints", {**base, **p.get("completeness", {})})
            if kind == "question":
                emit("questions", {**base, "class": p.get("class"), "fingerprint": p.get("fingerprint"),
                    "text": p.get("text"), "sequence": p.get("sequence")})
                if p.get("class") == "permission":
                    emit("permission_requests", {**base, "fingerprint": p.get("fingerprint"),
                        "classification": "heuristic_question_class", "outcome": None})
            if kind == "answer":
                emit("answers", {**base, "fingerprint": p.get("fingerprint"),
                    "decision": p.get("decision"), "latency_ms": p.get("latency_ms")})
            # Command observations deliberately exclude raw command text. This
            # is an uncertain text-derived hint, never an execution fact.
            if kind == "user_input" and isinstance(p.get("text"), str):
                line = p["text"].strip().splitlines()[0][:500] if p["text"].strip() else ""
                match = re.match(r"^(?:\$\s*)?([A-Za-z][A-Za-z0-9_.-]*)\s+", line)
                if match and match.group(1) in {"git", "gh", "go", "pnpm", "npm", "make", "aws", "rg", "cat", "sed", "curl", "pytest", "uv", "docker", "kubectl"}:
                    emit("command_observations", {**base, "command_name": match.group(1),
                        "text_sha256": hashlib.sha256(line.encode()).hexdigest(), "confidence": "heuristic"})

    for source, sid, raw in event_rows:
        decoded = json.loads(zlib.decompress(raw))
        occurred = dt.datetime.fromisoformat(decoded["occurred_at"].replace("Z", "+00:00"))
        if since <= occurred <= until:
            strict_counts[decoded["event_type"]] += 1
            if strict_first is None or occurred < strict_first:
                strict_first = occurred
            if strict_last is None or occurred > strict_last:
                strict_last = occurred
        identity = source, sid
        if identity != current:
            finish(current, current_events)
            current, current_events = identity, []
        current_events.append(decoded)
    finish(current, current_events)
    for name, stream in streams.items():
        stream.close()
        (dataset / f"{name}.jsonl.part").replace(dataset / f"{name}.jsonl")
    # Go's Event decoder ignores the extra organization_id field, so one
    # restricted on-disk file serves both the dataset and turn analyzer.
    link = dataset / "telemetry_events.jsonl"
    link.unlink(missing_ok=True)
    os.link(dataset / "events.jsonl", link)
    write_jsonl(dataset / "sessions.jsonl", sessions)
    for name in ("logical_interaction_turns", "github_associations"):
        write_jsonl(dataset / f"{name}.jsonl", [])
    write_jsonl(dataset / "analysis_findings.jsonl", findings)
    quality = {"full_archive_cached": all_cached, "manifest_generation": manifest["scan"].get("generation") or 0,
        "objects_listed": len(manifest["objects"]),
        "objects_cached": sum(object_path(data_dir, k, organization, site).exists() for k in manifest["objects"]),
        "sessions_in_event_window": len(sessions), "completeness": {name: all_in_window[name] for name in ("complete", "incomplete", "open", "unverified")},
        "events_normalized": counters["events"], "questions": counters["questions"],
        "answers": counters["answers"], "permission_class_questions": counters["permission_requests"],
        "command_hints": counters["command_observations"],
        "event_window_start": since.isoformat(), "event_window_end": until.isoformat()}
    quality["strict_window"] = {"events": sum(strict_counts.values()),
        "first_event_at": strict_first.isoformat() if strict_first else None,
        "last_event_at": strict_last.isoformat() if strict_last else None,
        "event_types": dict(strict_counts)}
    if checker_script:
        quality["bridge_checker"] = {"method": "checker.summarize per composite session",
            "composite_sessions": len(sessions), "statuses": dict(all_in_window), "scope_complete": all_cached}
    atomic_json(data_dir / "quality.json", quality)
    return quality


def main(argv=None):
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("sync", "analyze", "weekly"))
    parser.add_argument("--organization-id", required=True)
    parser.add_argument("--site", choices=SITES, default=SITE,
        help="Bridge site prefix; use a separate private data directory per site and organization")
    parser.add_argument("--profile", required=True, help="existing authorized AWS profile")
    parser.add_argument("--data-dir", required=True)
    parser.add_argument("--since", help="UTC ISO timestamp; defaults to 30 days before --until")
    parser.add_argument("--until", help="UTC ISO timestamp; defaults to now")
    parser.add_argument("--all-objects", action="store_true", help="download entire authorized org archive for reliable completeness")
    parser.add_argument("--max-pages", type=int, default=0, help="bounded metadata scan, for dry runs/tests")
    parser.add_argument("--max-objects", type=int, default=0, help="bounded download, for dry runs/tests")
    parser.add_argument("--metadata-only", action="store_true", help="paginate metadata without downloading objects")
    parser.add_argument("--bulk-sync", action="store_true", help="cache full authorized prefix with AWS CLI sync before verification")
    parser.add_argument("--bridge-checker", help="path to Bridge scripts/telemetry_completeness.py")
    parser.add_argument("--skip-go-analysis", action="store_true", help="leave logical-turn dataset empty")
    args = parser.parse_args(argv)
    if not UUID.fullmatch(args.organization_id):
        parser.error("organization ID must be a UUID")
    data_dir = checked_directory(args.data_dir)
    if args.action in ("analyze", "weekly"):
        (data_dir / "analysis_complete.json").unlink(missing_ok=True)
        (data_dir / "interaction_report.json").unlink(missing_ok=True)
        (data_dir / "go_analysis_quality.json").unlink(missing_ok=True)
    until = dt.datetime.fromisoformat(args.until.replace("Z", "+00:00")) if args.until else dt.datetime.now(dt.timezone.utc)
    since = dt.datetime.fromisoformat(args.since.replace("Z", "+00:00")) if args.since else until - dt.timedelta(days=30)
    if since.tzinfo is None or until.tzinfo is None or since > until:
        parser.error("require an ordered timezone-aware window")
    if args.action in ("sync", "weekly"):
        manifest = sync_manifest(data_dir, args.organization_id, args.profile, args.max_pages, args.site)
        if manifest["scan"]["complete"] and not args.metadata_only:
            if args.bulk_sync:
                if not args.all_objects:
                    parser.error("--bulk-sync requires --all-objects")
                target = data_dir / "objects" / args.site / args.organization_id
                target.mkdir(mode=0o700, parents=True, exist_ok=True)
                result = subprocess.run(["aws", "s3", "sync",
                    f"s3://{BUCKET}/{manifest['prefix']}", str(target),
                    "--region", REGION, "--profile", args.profile,
                    "--no-progress", "--only-show-errors"], capture_output=True, text=True, check=False)
                if result.returncode:
                    raise RuntimeError(f"scoped S3 cache sync failed: {result.stderr.strip()[:300]}")
            selected = download_manifest(manifest, data_dir, args.organization_id, args.profile,
                since, until, args.all_objects, args.max_objects)
        else:
            selected = 0
        print(json.dumps({"objects_listed": len(manifest["objects"]), "listing_complete": manifest["scan"]["complete"],
            "objects_selected_for_download": selected, "data_dir": str(data_dir)}))
        if args.action == "sync":
            return 0
    else:
        manifest = load_manifest(data_dir / "ballast-telemetry-manifest.json", args.organization_id, args.site)
    if not manifest["scan"]["complete"]:
        raise ValueError("metadata listing is incomplete; resume sync")
    db, index_counts = build_index(manifest, data_dir, args.organization_id)
    atomic_json(data_dir / "index_quality.json", index_counts)
    quality = export_datasets(manifest, db, data_dir, args.organization_id, since, until, args.bridge_checker)
    db.close()
    if not args.skip_go_analysis:
        repo = Path(__file__).resolve().parents[1]
        command = ["go", "run", "./cmd/telemetry-history-report",
            "--events", str(data_dir / "datasets" / "telemetry_events.jsonl"),
            "--turns", str(data_dir / "datasets" / "logical_interaction_turns.jsonl"),
            "--report", str(data_dir / "interaction_report.json"),
            "--since", since.isoformat(), "--until", until.isoformat()]
        result = subprocess.run(command, cwd=repo, capture_output=True, text=True, check=False)
        if result.returncode:
            raise RuntimeError(f"local Go analysis failed: {result.stderr.strip()[:300]}")
        atomic_json(data_dir / "go_analysis_quality.json", {
            "manifest_generation": quality["manifest_generation"],
            "event_window_start": quality["event_window_start"],
            "event_window_end": quality["event_window_end"],
            "report_sha256": hashlib.sha256((data_dir / "interaction_report.json").read_bytes()).hexdigest()})
    print(json.dumps({"index": index_counts, "quality": quality}))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (ValueError, RuntimeError, OSError, sqlite3.Error, json.JSONDecodeError) as exc:
        # Errors are metadata only; never include event text in exception paths.
        print(f"telemetry history failed: {str(exc)[:400]}", file=sys.stderr)
        sys.exit(1)
