#!/usr/bin/env python3
"""Create and score a private human-review dataset for telemetry classifiers."""

import argparse
import collections
import hashlib
import heapq
import json
import os
from pathlib import Path
import re
import sqlite3
import zlib

from telemetry_questions import parsed_time

TARGET_PER_STRATUM = {"question": 20, "redraw": 20, "output": 50, "answer": 20, "input": 20}
QUESTION_CLASSES = {"permission", "confirmation", "clarification", "choice", "unknown"}
PROVIDERS = ("claude", "codex")
SAMPLE_VERSION = "classifier-review-v2"


def identity(event):
    return (event["organization_id"], event["source_id"], event["session_id"], event["event_id"])
ANSI = re.compile(r"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))")


def cohort(provider):
    if provider.startswith("claude"):
        return "claude"
    if provider.startswith("codex"):
        return "codex"
    return None


def stratum(event, duplicates):
    provider = cohort(event.get("provider", ""))
    if provider is None:
        return None
    kind = event["event_type"]
    if kind == "question":
        if identity(event) in duplicates:
            return f"redraw:{provider}"
        cls = event.get("payload", {}).get("class")
        return f"question:{cls}:{provider}" if cls in QUESTION_CLASSES else None
    if kind == "provider_output":
        payload = event.get("payload", {})
        if not payload.get("text") and not payload.get("terminal"):
            return None
        return f"output:{provider}"
    if kind == "answer":
        return f"answer:{provider}"
    if kind == "user_input":
        return f"input:{provider}"
    return None


def quota(name):
    return TARGET_PER_STRATUM[name.split(":")[0]]


def private_excerpt(event):
    payload = event.get("payload", {})
    text = payload.get("text")
    if not isinstance(text, str) or not text:
        terminal = payload.get("terminal") or {}
        text = terminal.get("ansi") if isinstance(terminal, dict) else ""
    return ANSI.sub("", text or "")[-1600:]


def select_items(events, duplicates, orphan_answers=None):
    """Use stable hash priorities so reruns choose the same bounded sample."""
    heaps = collections.defaultdict(list)
    populations = collections.Counter()
    orphan_answers = orphan_answers or set()
    for event in events:
        group = stratum(event, duplicates)
        if group is None:
            continue
        populations[group] += 1
        key = json.dumps(identity(event), separators=(",", ":"))
        priority = int.from_bytes(hashlib.sha256(key.encode()).digest()[:8], "big")
        bucket = heaps[group]
        entry = (-priority, key, event)
        if len(bucket) < quota(group):
            heapq.heappush(bucket, entry)
        elif entry > bucket[0]:
            heapq.heapreplace(bucket, entry)
    items = []
    for group in sorted(heaps):
        for _, _, event in sorted(heaps[group], reverse=True):
            identifier = hashlib.sha256(json.dumps(identity(event), separators=(",", ":")).encode()).hexdigest()[:24]
            items.append({"item_id": identifier, "stratum": group,
                "organization_id": event.get("organization_id"), "source_id": event.get("source_id"),
                "session_id": event["session_id"], "event_id": event["event_id"],
                "occurred_at": event["occurred_at"], "provider": event.get("provider"),
                "recorded_class": event.get("payload", {}).get("class"),
                "recorded_decision": event.get("payload", {}).get("decision"),
                "detector_question": event["event_type"] == "question",
                "detector_duplicate": identity(event) in duplicates,
                "detector_answer_correlates": event["event_type"] == "answer" and identity(event) not in orphan_answers,
                "text_for_private_review": private_excerpt(event)})
    return items, dict(populations)


def attach_review_context(items, logical_questions, db):
    """Attach bounded local evidence needed to judge duplicate and answer labels."""
    by_event = {}
    for question in logical_questions:
        for event_id in question["event_ids"]:
            by_event[(question["organization_id"], question["source_id"], question["session_id"], event_id)] = question
        if question.get("answer_event_id"):
            by_event[(question["organization_id"], question["source_id"], question["session_id"], question["answer_event_id"])] = question

    def fetch(item, event_id):
        row = db.execute("""SELECT event_json FROM events WHERE organization_id=? AND source_id=?
            AND session_id=? AND event_id=?""", (item["organization_id"], item["source_id"],
            item["session_id"], event_id)).fetchone()
        return json.loads(zlib.decompress(row[0])) if row else None

    for item in items:
        question = by_event.get((item["organization_id"], item["source_id"], item["session_id"], item["event_id"]))
        related = []
        if question:
            for role, event_id in (("first_question", question["first_event_id"]),
                                   ("correlated_answer", question.get("answer_event_id"))):
                if not event_id or event_id == item["event_id"]:
                    continue
                event = fetch(item, event_id)
                if event:
                    related.append({"role": role, "event_id": event_id,
                        "occurred_at": event["occurred_at"], "text_for_private_review": private_excerpt(event)})
            item["logical_question_id"] = question["logical_question_id"]
            item["resolution"] = question["resolution"]
        elif item["stratum"].startswith("input:"):
            row = db.execute("""SELECT event_json FROM events WHERE organization_id=? AND source_id=?
                AND session_id=? AND event_type='question' AND occurred_at<=?
                ORDER BY occurred_at DESC, event_id DESC LIMIT 1""", (item["organization_id"],
                item["source_id"], item["session_id"], item["occurred_at"])).fetchone()
            if row:
                event = json.loads(zlib.decompress(row[0]))
                related.append({"role": "preceding_question", "event_id": event["event_id"],
                    "occurred_at": event["occurred_at"], "text_for_private_review": private_excerpt(event)})
        item["related_private_context"] = related
    return items


def write_private(path, value):
    staging = path.with_name(path.name + ".part")
    with staging.open("w", encoding="utf-8") as stream:
        os.chmod(staging, 0o600)
        if isinstance(value, str):
            stream.write(value)
        elif isinstance(value, list):
            for item in value:
                stream.write(json.dumps(item, ensure_ascii=False) + "\n")
        else:
            json.dump(value, stream, indent=2)
    staging.replace(path)


def sample(data_dir):
    data_dir = Path(data_dir).resolve()
    dataset = data_dir / "datasets"
    duplicates = {identity(json.loads(line)) for line in (dataset / "question_duplicate_observations.jsonl").open()}
    orphans = {(row["organization_id"], row["source_id"], row["session_id"], row["answer_event_id"])
        for line in (dataset / "orphan_answers.jsonl").open() if (row := json.loads(line))}
    quality = json.loads((data_dir / "quality.json").read_text())
    logical_quality = json.loads((data_dir / "logical_question_quality.json").read_text())
    provenance = {key: quality[key] for key in
        ("manifest_generation", "event_window_start", "event_window_end")}
    if any(logical_quality.get(key) != value for key, value in provenance.items()):
        raise ValueError("logical-question dataset does not match the selected analysis window")
    manifest = json.loads((data_dir / "ballast-telemetry-manifest.json").read_text())
    since, until = parsed_time(quality["event_window_start"]), parsed_time(quality["event_window_end"])
    db = sqlite3.connect(f"file:{data_dir / 'telemetry_compact.sqlite'}?mode=ro", uri=True)
    def events():
        for source, blob in db.execute("SELECT source_id,event_json FROM events WHERE event_type IN ('question','answer','provider_output','user_input')"):
            event = json.loads(zlib.decompress(blob))
            if since <= parsed_time(event["occurred_at"]) <= until:
                event["source_id"] = source
                event["organization_id"] = manifest["organization_id"]
                yield event
    items, populations = select_items(events(), duplicates, orphans)
    logical_questions = (json.loads(line) for line in (dataset / "logical_questions.jsonl").open())
    attach_review_context(items, logical_questions, db)
    db.close()
    review = data_dir / "classifier-review"
    review.mkdir(mode=0o700, exist_ok=True)
    os.chmod(review, 0o700)
    if (review / "labels.jsonl").exists():
        raise ValueError("archive the existing human-labeled review batch before resampling")
    write_private(review / "items.jsonl", items)
    sample_id = hashlib.sha256((review / "items.jsonl").read_bytes()).hexdigest()
    labels = [{"item_id": item["item_id"], "review_method": None, "reviewer": None,
        "actual_question": None, "true_class": None, "is_duplicate": None,
        "answer_correlates": None, "permission_request": None,
        "approval_decision": None, "notes": None} for item in items]
    write_private(review / "labels-template.jsonl", labels)
    summary = {"status": "PENDING_HUMAN_REVIEW", "sample_items": len(items),
        **provenance, "analyzer_version": logical_quality["analyzer_version"],
        "sample_version": SAMPLE_VERSION, "sample_id": sample_id,
        "strata": dict(collections.Counter(item["stratum"] for item in items)),
        "population_counts": populations, "precision": None, "recall": None,
        "false_positive_rate": None, "duplicate_accuracy": None,
        "answer_correlation_accuracy": None, "permission_accuracy": None,
        "approval_decision_accuracy": None,
        "limitation": "Stratified observation sample; metrics require human labels and output-to-question unit validation."}
    write_private(review / "summary.json", summary)
    instructions = """# Private telemetry classifier review

Review `items.jsonl` only on this authorized machine. Each record contains a bounded, previously redacted text excerpt, related first-question or answer excerpts where available, and metadata. Do not copy examples into Git, tickets, external LLMs, or shared spreadsheets. Fill a copy of `labels-template.jsonl` named `labels.jsonl` with a human reviewer identity, `review_method: \"human\"`, and applicable labels. Use `null` for evidence that cannot be determined.

For agent output and question records, label `actual_question` true only if the agent genuinely requests a human response; label `true_class` as permission, confirmation, clarification, choice, other, or null. For repeated question records, label `is_duplicate` true only if it is the same unresolved prompt redrawn, not a new request after an answer or submission. For answer records, label `answer_correlates` true only if it answers the referenced question; for input records, distinguish unrelated input in notes. Label `permission_request` true only for an actual approval request. Label `approval_decision` accepted, rejected, or changed only when that decision is visible; use none when no decision is observable. The collector's unknown value means no classifiable decision and is excluded from decision accuracy.

Score with `python3 -B scripts/telemetry_evaluation.py score --data-dir "$DATA_DIR"`. Scores are unweighted stratified-sample estimates with explicit denominators, not production-wide rates. Recall and false-positive rate across separate provider-output and question events remain provisional until observation-unit linkage and population weighting are validated. Unreviewed or LLM-generated labels are not ground truth.
"""
    write_private(review / "README.md", instructions)
    return summary


def rate(numerator, denominator):
    return numerator / denominator if denominator else None


def score_items(items, labels):
    by_id = {item["item_id"]: item for item in items}
    reviewed = []
    seen = set()
    for label in labels:
        item_id = label.get("item_id")
        if item_id in seen:
            raise ValueError(f"duplicate label item ID: {item_id}")
        seen.add(item_id)
        item = by_id.get(item_id)
        if item and label.get("review_method") == "human" and label.get("reviewer"):
            reviewed.append((item, label))
    positives = [(i, l) for i, l in reviewed if i["stratum"].startswith(("question:", "redraw:", "output:")) and type(l.get("actual_question")) is bool]
    tp = sum(i["detector_question"] and l["actual_question"] for i, l in positives)
    fp = sum(i["detector_question"] and not l["actual_question"] for i, l in positives)
    fn = sum(not i["detector_question"] and l["actual_question"] for i, l in positives)
    tn = sum(not i["detector_question"] and not l["actual_question"] for i, l in positives)
    duplicate = [(i, l) for i, l in reviewed if i["stratum"].startswith(("question:", "redraw:")) and type(l.get("is_duplicate")) is bool]
    permission = [(i, l) for i, l in reviewed if type(l.get("permission_request")) is bool and i["stratum"].startswith(("question:", "redraw:"))]
    answer = [(i, l) for i, l in reviewed if i["stratum"].startswith("answer:") and type(l.get("answer_correlates")) is bool]
    decisions = [(i, l) for i, l in reviewed if i["stratum"].startswith("answer:") and l.get("approval_decision") in {"accepted", "rejected", "changed"}]
    decision_unobservable = sum(i["stratum"].startswith("answer:") and l.get("approval_decision") == "none"
        for i, l in reviewed)
    return {"status": "HUMAN_REVIEW_PARTIAL" if len(reviewed) < len(items) else "HUMAN_REVIEW_COMPLETE",
        "reviewed_items": len(reviewed), "total_items": len(items),
        "question_confusion": {"tp": tp, "fp": fp, "fn": fn, "tn": tn},
        "question_precision": rate(tp, tp + fp), "question_recall_provisional": rate(tp, tp + fn),
        "false_positive_rate_provisional": rate(fp, fp + tn),
        "duplicate_accuracy": rate(sum(i["detector_duplicate"] == l["is_duplicate"] for i, l in duplicate), len(duplicate)),
        "answer_correlation_accuracy": rate(sum(i["detector_answer_correlates"] == l["answer_correlates"] for i, l in answer), len(answer)),
        "permission_accuracy": rate(sum((i["recorded_class"] == "permission") == l["permission_request"] for i, l in permission), len(permission)),
        "approval_decision_accuracy": rate(sum(i["recorded_decision"] == l["approval_decision"] for i, l in decisions), len(decisions)),
        "decision_unobservable": decision_unobservable,
        "denominators": {"question": len(positives), "duplicate": len(duplicate), "answer": len(answer),
            "permission": len(permission), "decision": len(decisions)},
        "caveat": "Unweighted stratified sample; production-wide rates require population weighting. Recall/FPR remain provisional until output/question observation units are linked."}


def score(data_dir):
    review = Path(data_dir).resolve() / "classifier-review"
    review_summary = json.loads((review / "summary.json").read_text())
    if (review_summary.get("sample_version") != SAMPLE_VERSION or
            review_summary.get("sample_id") != hashlib.sha256((review / "items.jsonl").read_bytes()).hexdigest()):
        raise ValueError("review sample provenance is missing or does not match its items")
    with (review / "items.jsonl").open() as stream:
        items = [json.loads(line) for line in stream]
    labels_path = review / "labels.jsonl"
    if not labels_path.exists():
        raise ValueError("human labels.jsonl does not exist")
    with labels_path.open() as stream:
        labels = [json.loads(line) for line in stream]
    summary = score_items(items, labels)
    summary.update({key: review_summary[key] for key in
        ("manifest_generation", "event_window_start", "event_window_end",
         "analyzer_version", "sample_version", "sample_id")})
    write_private(review / "scores.json", summary)
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("sample", "score"))
    parser.add_argument("--data-dir", required=True)
    args = parser.parse_args()
    os.umask(0o077)
    result = sample(args.data_dir) if args.action == "sample" else score(args.data_dir)
    print(json.dumps({k: v for k, v in result.items() if k not in ("strata", "population_counts")}))


if __name__ == "__main__":
    main()
