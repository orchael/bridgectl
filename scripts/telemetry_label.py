#!/usr/bin/env python3
"""Review private telemetry classifier examples in a local interactive terminal."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import sys

from telemetry_evaluation import write_private
from telemetry_history import checked_directory


def load_review(data_dir):
    data_dir = Path(data_dir).expanduser().resolve()
    if (not data_dir.is_dir() or data_dir.stat().st_mode & 0o077
            or any((parent / ".git" / "HEAD").is_file() or (parent / ".git").is_file()
                for parent in (data_dir, *data_dir.parents))):
        raise ValueError("review directory must be private and outside Git")
    review = data_dir / "classifier-review"
    items_path = review / "items.jsonl"
    summary = json.loads((review / "summary.json").read_text())
    if summary.get("sample_id") != hashlib.sha256(items_path.read_bytes()).hexdigest():
        raise ValueError("review sample checksum mismatch; labels were not changed")
    with items_path.open() as stream:
        items = [json.loads(line) for line in stream if line.strip()]
    labels_path = review / "labels.jsonl"
    if labels_path.exists():
        with labels_path.open() as stream:
            labels = [json.loads(line) for line in stream if line.strip()]
    else:
        labels = []
    valid_ids = {item["item_id"] for item in items}
    if len(valid_ids) != len(items) or len({row["item_id"] for row in labels}) != len(labels):
        raise ValueError("duplicate review item or label ID")
    if any(row["item_id"] not in valid_ids for row in labels):
        raise ValueError("labels belong to a different review sample")
    return review, items, labels


def progress(items, labels):
    complete = sum(row.get("review_method") == "human" and bool(row.get("reviewer")) for row in labels)
    return {"reviewed": complete, "total": len(items), "remaining": len(items) - complete}


def choice(prompt, options, input_fn=input):
    while True:
        value = input_fn(prompt).strip().lower()
        if value in options:
            return options[value]
        if value in {"q", "quit"}:
            raise KeyboardInterrupt


def label_item(item, reviewer, input_fn=input, output=print):
    output(f"\n{item['stratum']} | provider={item.get('provider')} | time={item.get('occurred_at')}")
    output(item.get("text_for_private_review") or "[No captured text]")
    for related in item.get("related_private_context", []):
        output(f"\n{related['role']} ({related.get('occurred_at')}):")
        output(related.get("text_for_private_review") or "[No captured text]")
    output("Use ? when the evidence is insufficient; q saves progress and exits.")
    row = {"item_id": item["item_id"], "review_method": "human", "reviewer": reviewer,
        "actual_question": None, "true_class": None, "is_duplicate": None,
        "answer_correlates": None, "permission_request": None,
        "approval_decision": None, "notes": None}
    yes_no = {"y": True, "n": False, "?": None}
    kind = item["stratum"].split(":", 1)[0]
    if kind in {"question", "redraw", "output"}:
        row["actual_question"] = choice("Genuine request for a human response? [y/n/?/q] ", yes_no, input_fn)
        if row["actual_question"]:
            row["true_class"] = choice("Class [p]ermission/[c]onfirmation/c[l]arification/ch[o]ice/o[t]her/[?] ",
                {"p": "permission", "c": "confirmation", "l": "clarification", "o": "choice", "t": "other", "?": None}, input_fn)
        if kind in {"question", "redraw"}:
            row["is_duplicate"] = choice("Same unresolved question redrawn, rather than a new request? [y/n/?/q] ", yes_no, input_fn)
            row["permission_request"] = choice("Actual permission request? [y/n/?/q] ", yes_no, input_fn)
    if kind == "answer":
        row["answer_correlates"] = choice("Does this answer the displayed related question? [y/n/?/q] ", yes_no, input_fn)
        row["approval_decision"] = choice("Visible decision [a]ccepted/[r]ejected/[c]hanged/[n]one/[?] ",
            {"a": "accepted", "r": "rejected", "c": "changed", "n": "none", "?": None}, input_fn)
    if kind == "input":
        row["notes"] = choice("Input relation [a]nswer/[u]nrelated/[?] ",
            {"a": "answer", "u": "unrelated", "?": None}, input_fn)
    return row


def review_items(data_dir, reviewer, limit=0, input_fn=input, output=print):
    checked_directory(data_dir)
    review, items, labels = load_review(data_dir)
    by_id = {row["item_id"]: row for row in labels}
    reviewed_now = 0
    for item in items:
        if item["item_id"] in by_id and by_id[item["item_id"]].get("review_method") == "human":
            continue
        if limit and reviewed_now >= limit:
            break
        try:
            row = label_item(item, reviewer, input_fn, output)
        except (KeyboardInterrupt, EOFError):
            break
        by_id[item["item_id"]] = row
        write_private(review / "labels.jsonl", [by_id[x["item_id"]] for x in items if x["item_id"] in by_id])
        reviewed_now += 1
        output(f"Saved. Progress: {progress(items, list(by_id.values()))}")
    return progress(items, list(by_id.values()))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", required=True)
    parser.add_argument("--reviewer")
    parser.add_argument("--limit", type=int, default=0)
    parser.add_argument("--status", action="store_true", help="show counts without excerpts")
    args = parser.parse_args()
    os.umask(0o077)
    if args.status:
        _, items, labels = load_review(args.data_dir)
        print(json.dumps(progress(items, labels)))
        return
    if not args.reviewer or not sys.stdin.isatty() or not sys.stdout.isatty():
        parser.error("interactive human review requires --reviewer and local input/output terminals")
    print(json.dumps(review_items(args.data_dir, args.reviewer, args.limit)))


if __name__ == "__main__":
    main()
