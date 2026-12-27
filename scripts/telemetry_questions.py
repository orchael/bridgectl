#!/usr/bin/env python3
"""Reconstruct logical questions from immutable Bridge telemetry events.

This is a derived, privacy-preserving analysis layer. It never edits source
events and does not assert semantic classifier correctness without human labels.
"""

import argparse
import collections
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import zlib

ANALYZER_VERSION = "logical-question-v2"
REDRAW_GAP_SECONDS = 60


def parsed_time(value):
    return dt.datetime.fromisoformat(value.replace("Z", "+00:00"))


def normalized_text(value):
    return " ".join((value or "").split())


def event_sequence(event):
    value = event.get("payload", {}).get("sequence")
    return value if type(value) is int and value > 0 else None


def question_id(organization, source, session, event_id):
    return hashlib.sha256(f"{organization}/{source}/{session}/{event_id}".encode()).hexdigest()[:24]


def reconstruct(events, organization, source, session, session_status, redraw_gap_seconds=REDRAW_GAP_SECONDS):
    """Return logical questions, duplicate observations, and orphan answers.

    Input must be ordered by collector sequence, timestamp, then event ID.
    Exact redacted text is compared only in memory; output contains IDs and
    fingerprints but no question or answer text.
    """
    records = []
    pending_by_fingerprint = {}
    duplicates = []
    orphan_answers = []
    active = {}
    fingerprints_seen = set()
    last_snapshot_at = None
    action_epoch = 0
    pending_input = False
    for event in events:
        kind = event.get("event_type")
        payload = event.get("payload", {})
        when = parsed_time(event["occurred_at"])
        sequence = event_sequence(event)
        if kind == "provider_output":
            if payload.get("terminal") is not None:
                last_snapshot_at = when
            continue
        if kind == "user_input":
            pending_input = True
            text = payload.get("text")
            if isinstance(text, str) and ("\r" in text or "\n" in text):
                action_epoch += 1
                pending_input = False
            continue
        if kind == "answer":
            fingerprint = payload.get("fingerprint")
            fingerprint = fingerprint if isinstance(fingerprint, str) and fingerprint.strip() else None
            candidates = pending_by_fingerprint.get(fingerprint) if fingerprint else None
            if candidates:
                matched = candidates.pop()
                matched["answer_event_id"] = event["event_id"]
                matched["answer_at"] = event["occurred_at"]
                matched["decision"] = payload.get("decision")
                matched["answer_correlation"] = "exact_fingerprint_pending_question"
                matched["wait_ms"] = max(0, int((when - parsed_time(matched["first_at"])).total_seconds() * 1000))
                matched["resolution"] = "answered"
            else:
                orphan_answers.append({"organization_id": organization, "source_id": source,
                    "session_id": session, "answer_event_id": event["event_id"],
                    "fingerprint": fingerprint,
                    "reason": "missing_fingerprint" if not fingerprint else "no_pending_fingerprint"})
            action_epoch += 1
            pending_input = False
            continue
        if kind != "question":
            continue
        fingerprint = payload.get("fingerprint")
        fingerprint = fingerprint if isinstance(fingerprint, str) and fingerprint.strip() else None
        text = normalized_text(payload.get("text"))
        key = fingerprint, text
        prior = active.get(key) if fingerprint else None
        gap = (when - parsed_time(prior["last_at"])).total_seconds() if prior else None
        same_epoch = bool(prior and prior["action_epoch"] == action_epoch and prior["answer_event_id"] is None)
        terminal_evidence = bool(last_snapshot_at and 0 <= (when - last_snapshot_at).total_seconds() <= 2)
        if (same_epoch and gap is not None and 0 <= gap <= redraw_gap_seconds):
            prior["last_at"] = event["occurred_at"]
            prior["last_sequence"] = sequence
            prior["event_ids"].append(event["event_id"])
            prior["duplicate_count"] += 1
            prior["terminal_snapshot_supported"] |= terminal_evidence
            duplicates.append({"organization_id": organization, "source_id": source,
                "session_id": session, "event_id": event["event_id"],
                "occurred_at": event["occurred_at"],
                "logical_question_id": prior["logical_question_id"],
                "reason": "rapid_redraw" if gap <= 2 else "same_unanswered_question",
                "gap_ms": int(gap * 1000), "terminal_snapshot_supported": terminal_evidence,
                "analyzer_version": ANALYZER_VERSION})
            continue
        repeat_reason = None
        if prior:
            if prior["answer_event_id"] is not None:
                repeat_reason = "after_answer"
            elif prior["action_epoch"] != action_epoch:
                repeat_reason = "after_human_submission"
                if prior["resolution"] is None:
                    prior["resolution"] = "unresolved_after_human_input"
            elif gap is not None and gap > redraw_gap_seconds:
                repeat_reason = "after_gap"
            else:
                repeat_reason = "order_or_time_anomaly"
        elif fingerprint and fingerprint in fingerprints_seen:
            repeat_reason = "similar_wording_new_question"
        elif not fingerprint:
            repeat_reason = "missing_fingerprint"
        record = {"organization_id": organization, "source_id": source, "session_id": session,
            "logical_question_id": question_id(organization, source, session, event["event_id"]),
            "analyzer_version": ANALYZER_VERSION, "first_event_id": event["event_id"],
            "event_ids": [event["event_id"]], "first_at": event["occurred_at"],
            "last_at": event["occurred_at"], "first_sequence": sequence,
            "last_sequence": sequence, "provider": event.get("provider"),
            "class": payload.get("class"), "fingerprint": fingerprint,
            "duplicate_count": 0, "terminal_snapshot_supported": terminal_evidence,
            "repeat_reason": repeat_reason, "action_epoch": action_epoch,
            "intervening_input_fragment_seen": pending_input,
            "answer_event_id": None, "answer_at": None, "answer_correlation": None,
            "decision": None, "wait_ms": None, "resolution": None,
            "semantic_label": "unreviewed", "session_completeness": session_status}
        records.append(record)
        if fingerprint:
            active[key] = record
            fingerprints_seen.add(fingerprint)
            pending_by_fingerprint.setdefault(fingerprint, []).append(record)
    for record in records:
        if not record["fingerprint"] or record["answer_event_id"] is None and session_status != "complete":
            record["resolution"] = "unverified"
        elif record["resolution"] is None:
            record["resolution"] = "unresolved"
        record.pop("action_epoch")
    return records, duplicates, orphan_answers


def write_rows(path, rows):
    staging = path.with_name(path.name + ".part")
    with staging.open("w", encoding="utf-8") as stream:
        os.chmod(staging, 0o600)
        for row in rows:
            stream.write(json.dumps(row, separators=(",", ":"), ensure_ascii=False) + "\n")
    staging.replace(path)


def reconstruct_dataset(data_dir):
    data_dir = Path(data_dir).resolve()
    dataset = data_dir / "datasets"
    sessions = [json.loads(line) for line in (dataset / "sessions.jsonl").open()]
    db = sqlite3.connect(f"file:{data_dir / 'telemetry_compact.sqlite'}?mode=ro", uri=True)
    questions, duplicates, orphans = [], [], []
    for item in sessions:
        org, source, session = item["organization_id"], item["source_id"], item["session_id"]
        cursor = db.execute("""SELECT event_json FROM events WHERE organization_id=? AND source_id=? AND session_id=?
            AND event_type IN ('question','answer','user_input','provider_output','session_started','session_ended')
            ORDER BY COALESCE(sequence,0),occurred_at,event_id""", (org, source, session))
        events = (json.loads(zlib.decompress(row[0])) for row in cursor)
        q, d, a = reconstruct(events, org, source, session, item["status"])
        questions.extend(q)
        duplicates.extend(d)
        orphans.extend(a)
    db.close()
    write_rows(dataset / "logical_questions.jsonl", questions)
    write_rows(dataset / "question_duplicate_observations.jsonl", duplicates)
    write_rows(dataset / "orphan_answers.jsonl", orphans)
    quality = json.loads((data_dir / "quality.json").read_text())
    since, until = parsed_time(quality["event_window_start"]), parsed_time(quality["event_window_end"])
    in_window = lambda row, field: since <= parsed_time(row[field]) <= until
    strict = [q for q in questions if in_window(q, "first_at")]
    strict_duplicates = [d for d in duplicates if in_window(d, "occurred_at")]
    summary = {"analyzer_version": ANALYZER_VERSION,
        "manifest_generation": quality.get("manifest_generation") or 0,
        "event_window_start": quality["event_window_start"],
        "event_window_end": quality["event_window_end"],
        "selection_basis": "complete history of sessions intersecting the event window",
        "raw_question_events_selected_sessions": quality["questions"],
        "raw_question_events_strict_window": quality["strict_window"]["event_types"].get("question", 0),
        "logical_questions_selected_sessions": len(questions), "logical_questions_strict_window": len(strict),
        "duplicate_observations_selected_sessions": len(duplicates),
        "duplicate_observations_strict_window": len(strict_duplicates),
        "duplicate_observations_terminal_supported_strict_window": sum(d["terminal_snapshot_supported"] for d in strict_duplicates),
        "duplicate_observations_timing_only_strict_window": sum(not d["terminal_snapshot_supported"] for d in strict_duplicates),
        "answered_selected_sessions": sum(q["resolution"] == "answered" for q in questions),
        "answered_strict_first_question_window": sum(q["resolution"] == "answered" for q in strict),
        "unresolved_complete_strict_window": sum(q["resolution"].startswith("unresolved") and q["session_completeness"] == "complete" for q in strict),
        "unverified_strict_window": sum(q["resolution"] == "unverified" for q in strict),
        "orphan_answer_events": len(orphans),
        "semantic_false_positive_rate": None,
        "limitations": ["fingerprint/text redraw grouping is deterministic but unvalidated semantically",
            "missing text and fragmented human input can hide submission boundaries",
            "session wall time is not agent active time"]}
    path = data_dir / "logical_question_quality.json"
    path.write_text(json.dumps(summary, indent=2))
    os.chmod(path, 0o600)
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", required=True)
    args = parser.parse_args()
    os.umask(0o077)
    print(json.dumps(reconstruct_dataset(args.data_dir)))


if __name__ == "__main__":
    main()
