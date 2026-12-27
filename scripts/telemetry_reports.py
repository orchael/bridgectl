#!/usr/bin/env python3
"""Generate aggregate-only Ballast reports from a restricted local dataset."""

import argparse
import collections
import datetime as dt
import hashlib
import json
import math
import os
from pathlib import Path
import statistics

from telemetry_history import atomic_json


def rows(path):
    with path.open(encoding="utf-8") as stream:
        for line in stream:
            if line.strip():
                yield json.loads(line)


def safe_write(path, content):
    path.write_text(content, encoding="utf-8")
    os.chmod(path, 0o600)


def formatted_count(value):
    return f"{value:,}" if type(value) is int else "unknown"


def session_key(row):
    return row["organization_id"], row["source_id"], row["session_id"]


def review_matches(record, quality, logical_quality):
    return bool(record and all(record.get(key) == quality.get(key) for key in
        ("manifest_generation", "event_window_start", "event_window_end"))
        and record.get("analyzer_version") == logical_quality.get("analyzer_version")
        and record.get("sample_version") and record.get("sample_id"))


def render(data_dir):
    data_dir = Path(data_dir).resolve()
    (data_dir / "analysis_complete.json").unlink(missing_ok=True)
    stage_outputs = (data_dir / "quality.json", data_dir / "go_analysis_quality.json",
        data_dir / "logical_question_quality.json",
        data_dir / "github_quality.json", data_dir / "github_outcomes.json")
    go_report = data_dir / "interaction_report.json"
    if (not all(path.is_file() for path in (*stage_outputs, go_report))
            or any(earlier.stat().st_mtime_ns > later.stat().st_mtime_ns
                for earlier, later in zip(stage_outputs, stage_outputs[1:]))
            or not stage_outputs[0].stat().st_mtime_ns <= go_report.stat().st_mtime_ns <= stage_outputs[1].stat().st_mtime_ns):
        raise ValueError("analysis stages are missing or stale; rerun normalization, Go analysis, questions, GitHub enrichment and outcomes")
    manifest = json.loads((data_dir / "ballast-telemetry-manifest.json").read_text())
    stage_metadata = [json.loads(path.read_text()) for path in stage_outputs]
    quality = stage_metadata[0]
    generation = manifest.get("scan", {}).get("generation") or 0
    if (any(stage.get("manifest_generation") != generation or
            stage.get("event_window_start") != quality["event_window_start"] or
            stage.get("event_window_end") != quality["event_window_end"]
            for stage in stage_metadata)
            or stage_metadata[1].get("report_sha256") != hashlib.sha256(go_report.read_bytes()).hexdigest()):
        raise ValueError("analysis stage provenance does not match the current manifest and event window")
    dataset = data_dir / "datasets"
    dataset_names = ("objects", "sessions", "github_associations", "logical_questions",
        "questions", "answers", "session_context", "logical_interaction_turns", "command_observations")
    required_datasets = tuple(dataset / f"{name}.jsonl" for name in dataset_names)
    if not all(path.is_file() for path in required_datasets):
        raise ValueError("required normalized dataset is missing; rerun the analysis stages")
    association_sha256 = hashlib.sha256((dataset / "github_associations.jsonl").read_bytes()).hexdigest()
    if (stage_metadata[3].get("association_sha256") != association_sha256
            or stage_metadata[4].get("association_sha256") != association_sha256):
        raise ValueError("GitHub association dataset does not match completed enrichment and outcomes")
    output = data_dir / "reports"
    output.mkdir(mode=0o700, exist_ok=True)
    os.chmod(output, 0o700)
    index = json.loads((data_dir / "index_quality.json").read_text()) if (data_dir / "index_quality.json").exists() else {}
    github = stage_metadata[3]
    outcomes = stage_metadata[4]
    late = json.loads((data_dir / "late_arrivals.json").read_text()) if (data_dir / "late_arrivals.json").exists() else {}
    logical_quality = stage_metadata[2]
    review_quality = json.loads((data_dir / "classifier-review" / "summary.json").read_text()) if (data_dir / "classifier-review" / "summary.json").exists() else {}
    review_scores = json.loads((data_dir / "classifier-review" / "scores.json").read_text()) if (data_dir / "classifier-review" / "scores.json").exists() else None
    review_items = data_dir / "classifier-review" / "items.jsonl"
    sample_current = (review_matches(review_quality, quality, logical_quality)
        and review_items.is_file()
        and review_quality["sample_id"] == hashlib.sha256(review_items.read_bytes()).hexdigest())
    scores_current = (sample_current and review_matches(review_scores, quality, logical_quality)
        and review_scores["sample_id"] == review_quality["sample_id"]
        and review_scores["sample_version"] == review_quality["sample_version"])
    if not sample_current and review_quality:
        review_quality = {**review_quality, "status": "HISTORICAL_SAMPLE_EXCLUDED"}
    review_note = ("Retained classifier sample belongs to a different analysis window or analyzer and is excluded."
        if review_quality.get("status") == "HISTORICAL_SAMPLE_EXCLUDED" else
        "Human review: " + str({k: review_scores.get(k) for k in
        ("status", "reviewed_items", "question_precision", "question_recall_provisional",
         "false_positive_rate_provisional", "duplicate_accuracy", "answer_correlation_accuracy",
         "permission_accuracy", "approval_decision_accuracy", "denominators", "caveat")})
        if scores_current else
        "Stored classifier scores belong to a different sample or event window and are excluded."
        if review_scores else
        "Human labels are pending; classifier precision, recall, false-positive rate, duplicate accuracy, answer correlation, permission accuracy and decision accuracy remain unmeasured.")
    objects = list(rows(dataset / "objects.jsonl"))
    sessions = list(rows(dataset / "sessions.jsonl"))
    associations = list(rows(dataset / "github_associations.jsonl"))
    logical_questions = list(rows(dataset / "logical_questions.jsonl"))
    complete = {session_key(s) for s in sessions if s["status"] == "complete"}
    questions = list(rows(dataset / "questions.jsonl"))
    answers = list(rows(dataset / "answers.jsonl"))
    contexts = list(rows(dataset / "session_context.jsonl"))
    fp = collections.Counter(q.get("fingerprint") for q in questions if q.get("fingerprint"))
    fp_sessions = collections.defaultdict(set)
    for q in questions:
        if q.get("fingerprint"):
            fp_sessions[q["fingerprint"]].add(session_key(q))
    classes = collections.Counter(q.get("class") or "unknown" for q in questions)
    decisions = collections.Counter(a.get("decision") for a in answers)
    latency = [a["latency_ms"] for a in answers if type(a.get("latency_ms")) is int and 0 <= a["latency_ms"] <= 86400000]
    outlier_latency = sum(type(a.get("latency_ms")) is int and a["latency_ms"] > 86400000 for a in answers)
    turn_counts = collections.Counter(t.get("direction") for t in rows(dataset / "logical_interaction_turns.jsonl")
        if t.get("chunk_index", 0) == 0)
    commands = collections.Counter(c.get("command_name") for c in rows(dataset / "command_observations.jsonl"))
    provider_sessions = collections.Counter(p for s in sessions for p in s.get("providers", []))
    repeated = sum(n > 1 for n in fp.values())
    cross_session = sum(len(v) > 1 for v in fp_sessions.values())
    composite_fp = collections.Counter((*session_key(q), q["fingerprint"]) for q in questions if q.get("fingerprint"))
    question_fingerprints_by_session = collections.defaultdict(set)
    for organization, source, session, fingerprint in composite_fp:
        question_fingerprints_by_session[(organization, source, session)].add(fingerprint)
    distinct_per_session = [len(question_fingerprints_by_session[session_key(s)]) for s in sessions]
    near_redraw = 0
    last_question = {}
    for q in sorted(questions, key=lambda row: (*session_key(row), dt.datetime.fromisoformat(row["occurred_at"].replace("Z", "+00:00")))):
        if not q.get("fingerprint"):
            continue
        key = *session_key(q), q.get("fingerprint")
        when = dt.datetime.fromisoformat(q["occurred_at"].replace("Z", "+00:00"))
        prior = last_question.get(key)
        if prior is not None and 0 <= (when - prior).total_seconds() <= 2:
            near_redraw += 1
        last_question[key] = when
    question_pairs = {(*session_key(q), q["fingerprint"]) for q in questions if q.get("fingerprint")}
    confirmed_answers = sum(bool(a.get("fingerprint")) and
        (*session_key(a), a["fingerprint"]) in question_pairs for a in answers)
    answer_pairs = {(*session_key(a), a["fingerprint"]) for a in answers if a.get("fingerprint")}
    sample = []
    for label in sorted(classes):
        group = [q for q in questions if (q.get("class") or "unknown") == label]
        for q in (group[:3] + group[-3:]):
            key = *session_key(q), q.get("fingerprint")
            sample.append({"class": label, "text_length": len(q.get("text") or ""),
                "ends_question_mark": (q.get("text") or "").strip().endswith("?"),
                "same_fingerprint_events_in_session": composite_fp.get(key, 0),
                "matched_answer": bool(q.get("fingerprint")) and key in answer_pairs})
    safe_write(data_dir / "question_structural_review.json", json.dumps({"sample_size": len(sample),
        "selection": "first and last three per classifier class in deterministic dataset order",
        "features_only": sample, "semantic_precision": None}, indent=2))
    source_count = len({s["source_id"] for s in sessions})
    anchor = f"Session selection window: {quality['event_window_start']} to {quality['event_window_end']} (event time). All objects cached: **{quality['full_archive_cached']}**. Selected sessions include their complete history, which may begin before the window."
    coverage = f"{quality['objects_listed']:,} objects listed; {quality['objects_cached']:,} cached; {len(sessions):,} sessions across {source_count} sources. Status counts: {quality['completeness']}."
    limits = "Counts are from configured capture policy and verified archive objects. Text-derived question classes and command hints are not structured approvals or executions. No raw conversation text is published."
    strict = quality.get("strict_window", {})
    window_start = dt.datetime.fromisoformat(quality["event_window_start"])
    window_end = dt.datetime.fromisoformat(quality["event_window_end"])
    strict_logical = [q for q in logical_questions if window_start <= dt.datetime.fromisoformat(q["first_at"].replace("Z", "+00:00")) <= window_end]
    status_by_session = {session_key(s): s["status"] for s in sessions}
    complete_logical = [q for q in strict_logical if status_by_session.get(session_key(q)) == "complete"]
    logical_per_complete = collections.Counter(session_key(q) for q in complete_logical)
    per_complete_values = [logical_per_complete[session_key(s)] for s in sessions if s["status"] == "complete"]
    logical_by_provider = collections.Counter(q.get("provider") for q in strict_logical)
    verified_repo_by_session = {session_key(a): a["repository"] for a in associations
        if a.get("start_verified") and a.get("repository")}
    logical_by_verified_repo = collections.Counter(verified_repo_by_session[session_key(q)]
        for q in strict_logical if session_key(q) in verified_repo_by_session)
    permission_logical = [q for q in strict_logical if q.get("class") == "permission"]
    logical_wait = [q["wait_ms"] for q in complete_logical if q.get("resolution") == "answered"
        and type(q.get("wait_ms")) is int and 0 <= q["wait_ms"] <= 86400000]
    permission_counts = collections.Counter(q.get("fingerprint") for q in permission_logical)
    permission_table = "\n".join(f"| `{fingerprint[:12] if fingerprint else 'unknown'}` | {count} |" for fingerprint, count in permission_counts.most_common(10))
    logical_summary = (f"Corrected strict-window questions: {formatted_count(logical_quality.get('logical_questions_strict_window'))} "
        f"logical questions from {formatted_count(logical_quality.get('raw_question_events_strict_window'))} raw question events; "
        f"{formatted_count(logical_quality.get('duplicate_observations_strict_window'))} grouped duplicate observations. "
        f"Answered logical questions: {formatted_count(logical_quality.get('answered_strict_first_question_window'))}; "
        f"unresolved in complete sessions: {formatted_count(logical_quality.get('unresolved_complete_strict_window'))}; "
        f"unverified in open/incomplete sessions: {formatted_count(logical_quality.get('unverified_strict_window'))}. "
        f"Terminal snapshot supported duplicates: {formatted_count(logical_quality.get('duplicate_observations_terminal_supported_strict_window'))}; "
        f"timing-only grouped duplicates: {formatted_count(logical_quality.get('duplicate_observations_timing_only_strict_window'))}. "
        f"Semantic false-positive estimate: unavailable ({review_quality.get('status', 'no review dataset')}).") if logical_quality else "Logical-question reconstruction has not run."
    uploaded = [o for o in objects if window_start <= dt.datetime.fromisoformat(o["last_modified"].replace("Z", "+00:00")) <= window_end]
    inventory = (f"Full authorized archive: {len(objects):,} objects, {sum(o['size'] for o in objects):,} compressed bytes, "
        f"{len({o['source_id'] for o in objects})} sources. Upload-time window: {len(uploaded):,} objects, "
        f"{sum(o['size'] for o in uploaded):,} compressed bytes, {len({o['source_id'] for o in uploaded})} sources. "
        "Upload time is not event time.")
    strict_summary = (f"Strictly inside the event window: {formatted_count(strict.get('events'))} events; "
        f"{strict.get('event_types', {}).get('question', 0):,} questions; "
        f"{strict.get('event_types', {}).get('answer', 0):,} answers; "
        f"{strict.get('event_types', {}).get('user_input', 0):,} human-input events; "
        f"{strict.get('event_types', {}).get('provider_output', 0):,} provider-output events. "
        f"Earliest/latest event: {strict.get('first_event_at', 'unknown')} / {strict.get('last_event_at', 'unknown')}.") if strict else "Strict event-window count not computed."

    safe_write(output / "ballast-telemetry-quality-report.md", f"""# Telemetry quality report

{anchor}

{coverage}

{inventory}

{strict_summary}

{logical_summary} Analyzer version: {logical_quality.get('analyzer_version', 'not run')}. Original events are unchanged; derived questions and duplicate observations have event-ID provenance.

Providers represented among selected sessions: {dict(provider_sessions)}. A session can contain more than one provider, so these memberships may sum above the session count.

The local index contains {quality['events_normalized']:,} normalized events. Duplicate event IDs during indexing: {index.get('duplicates', index.get('duplicate_event_ids', 'unknown'))}; conflicting duplicates: {index.get('conflicts', index.get('conflicting_duplicate_ids', 'unknown'))}; broken fragment groups: {index.get('broken_fragments', 'unknown')}. The Bridge checker result is {quality.get('bridge_checker', 'not run on full archive')}.

Upload delay audit: {late.get('over_1d', 'unknown')} events arrived more than one day after their event timestamp; {late.get('over_7d', 'unknown')} more than seven days later. The manifest keeps upload and event times separately, and weekly scans revisit the full prefix.

Session completeness is based on composite organization/source/session identity and cumulative checkpoints. A complete status requires the full authorized archive cache, start and end checkpoint flags, contiguous sequence coverage, and no recorded drops/failures/omissions. Missing objects, unsequenced events, or fragment failures must be treated as quality defects before causal analysis.

Question-friction validation: {len(questions):,} question events, {len(answers):,} answer events, {classes.get('permission',0):,} permission-class questions, {len(composite_fp):,} distinct source/session/fingerprint combinations, and {near_redraw:,} same-fingerprint repeats within two seconds. {confirmed_answers:,} answers share a fingerprint with a question in the same source/session. {len(question_pairs & answer_pairs):,} of {len(question_pairs):,} distinct question fingerprints have an observed answer fingerprint ({100 * len(question_pairs & answer_pairs) / len(question_pairs) if question_pairs else 0:.2f}% fingerprint coverage). {len(latency)} answer latencies are within 24 hours; {outlier_latency} exceed that bound. The high near-repeat count is evidence of redraw duplication, but semantic classifier precision and unanswered-question coverage remain unknown without a privacy-controlled manual transcript review and native request IDs. Capture policy and provider behavior remain potential contributors.

A deterministic, locally retained structural review sampled {len(sample)} question records across classifier classes and inspected lengths, punctuation, same-session fingerprint recurrence, and matching answers without exposing text. This can detect redraw patterns; it cannot establish semantic precision or whether a prompt was a genuine human interruption.

The private human-review workflow selected {review_quality.get('sample_items', 0)} stratified interactions across Claude Code, Codex, question classes, redraws, ordinary output, answers, and input. Sample status: {review_quality.get('status', 'unavailable')}. {review_note} No LLM labels are treated as ground truth.

{limits}
""")

    categories = [
        ("Recurring human questions", f"{len(strict_logical):,} logical question candidates; {formatted_count(logical_quality.get('duplicate_observations_strict_window'))} grouped duplicate observations", "derived counts; semantic intent unvalidated"),
        ("Common permission requests", f"{len(permission_logical):,} logical permission-class candidates", "heuristic; no structured grant outcome"),
        ("Human waiting time", f"{len(logical_wait)} complete-session matched intervals; median {statistics.median(logical_wait) if logical_wait else 'unknown'} ms", "observed interval, not recoverable time"),
        ("Repeated shell commands", f"{sum(commands.values())} text-derived human command hints", "agent command execution unavailable"),
        ("Failed commands and retries", "not measured", "structured tool results absent"),
        ("Incorrect tooling selection", "not measured", "needs reviewed task intent and structured tool calls"),
        ("Repeated repository discovery", "not measured", "terminal text alone is insufficient"),
        ("Repeated documentation searches", "not measured", "structured search calls absent"),
        ("Repeated testing and validation", "not measured", "structured command results absent"),
        ("Repeated GitHub and CI interactions", "not measured", "structured calls and session outcome joins incomplete"),
        ("Repeated human corrections", f"{decisions.get('changed',0)} answer decisions classified changed", "heuristic; not necessarily a correction"),
        ("Deterministic hook candidates", "not yet ranked", "requires reviewed repetition and safety boundary"),
        ("MCP tool candidates", "not yet ranked", "requires verified tool-call and failure evidence"),
        ("Ballast rule/skill opportunities", "not yet ranked", "requires classifier precision and outcome comparison"),
    ]
    table = "\n".join(f"| {name} | {metric} | {evidence} |" for name, metric, evidence in categories)
    safe_write(output / "ballast-agent-interaction-analysis.md", f"""# Ballast agent interaction analysis

{anchor}

{coverage}

{strict_summary}

Observed logical turns from bridgectl's existing analyzer: {dict(turn_counts)}. Original question classes: {dict(classes)}. Answer decisions: {dict(decisions)}. {len(complete_logical):,} corrected logical question candidates occurred in complete sessions, with a median of {statistics.median(per_complete_values) if per_complete_values else 'unknown'} per complete session. This is still a classifier candidate count, not a validated count of human interruptions. Questions per agent-hour are unavailable because session wall time does not measure active agent time. The median bounded first-question-to-answer interval in complete sessions is {statistics.median(logical_wait) if logical_wait else 'unknown'} ms; it is not automatically recoverable time.

Logical candidates by provider: {dict(logical_by_provider)}. For sessions with an exact repository/start-commit match, logical candidates by verified repository: {dict(logical_by_verified_repo)}. Other sessions remain pseudonymous and are excluded from the repository breakdown; these counts are not normalized by provider hours or repository activity.

| Question | Result | Evidence quality |
| --- | --- | --- |
{table}

{limits}
""")

    findings = [
        {"id": "terminal-redraw-deduplication", "rank": 1, "evidence": {"raw_question_events_strict": strict.get("event_types", {}).get("question"),
            "logical_questions_strict": len(strict_logical), "duplicate_observations_strict": logical_quality.get("duplicate_observations_strict_window"),
            "terminal_supported_strict": logical_quality.get("duplicate_observations_terminal_supported_strict_window"),
            "timing_only_strict": logical_quality.get("duplicate_observations_timing_only_strict_window"),
            "analyzer_version": logical_quality.get("analyzer_version")},
         "frequency": logical_quality.get("duplicate_observations_strict_window"), "human_time_ms": None,
         "expected_benefit": "accurate question denominator; human time savings unmeasured", "potential_savings": None,
         "confidence": "high for terminal-snapshot-supported grouping, medium for timing-only grouping; semantic precision unmeasured", "implementation_effort": "low", "owner": "bridgectl analysis",
         "recommendation": "bridgectl enhancement", "security": "keep raw text in authorized local storage",
         "success_criterion": "human-reviewed duplicate accuracy is reported and exceeds an agreed threshold"},
        {"id": "question-answer-gap", "rank": 2, "evidence": {"logical_questions_strict": len(strict_logical),
            "answered": logical_quality.get("answered_strict_first_question_window"),
            "unresolved_complete": logical_quality.get("unresolved_complete_strict_window")},
         "frequency": len(strict_logical), "human_time_ms": None, "observed_response_latency_ms": sum(logical_wait),
         "expected_benefit": "better friction measurement after human labels", "potential_savings": None,
         "confidence": "medium for correlation, unknown semantic precision", "implementation_effort": "medium", "owner": "bridgectl",
         "recommendation": "bridgectl enhancement", "security": "keep review examples private",
         "success_criterion": "human-reviewed question precision and answer correlation reported on complete sessions"},
        {"id": "permission-outcome-structure", "rank": 3, "evidence": {"logical_permission_candidates_strict": len(permission_logical)},
         "frequency": len(permission_logical), "human_time_ms": None, "potential_savings": None,
         "expected_benefit": "distinguish actual approvals from terminal text", "confidence": "low until human validation", "implementation_effort": "medium", "owner": "bridgectl",
         "recommendation": "no permission change; native instrumentation proposal", "security": "no automatic approval from observed frequency",
         "success_criterion": "native permission request/decision IDs and outcomes captured without secrets"},
        {"id": "recurrent-question-fingerprints", "rank": 4, "evidence": {"repeated_fingerprints": repeated, "cross_session_fingerprints": cross_session},
         "frequency": repeated, "human_time_ms": None, "potential_savings": None,
         "expected_benefit": "targeted Ballast guidance only after semantic validation",
         "confidence": "medium until manual semantic review", "implementation_effort": "low", "owner": "Ballast",
         "recommendation": "no change pending validation", "security": "preserve sensitive approval prompts",
         "success_criterion": "reviewed recurrent low-information questions decrease without more rejections or corrections"},
        {"id": "github-outcome-join", "rank": 5, "evidence": github,
         "frequency": github.get("joins", {}).get("unavailable"), "human_time_ms": None, "potential_savings": None,
         "expected_benefit": "measurable CI and PR outcomes with explicit attribution",
         "confidence": "high", "implementation_effort": "medium", "owner": "bridgectl and Bridge",
         "recommendation": "bridgectl enhancement", "security": "tenant-scope pseudonyms and verify GitHub IDs",
         "success_criterion": "explicit verified end commit and PR association coverage measured"},
    ]
    for finding in findings:
        finding["risk"] = finding["security"]
        finding["acceptance_criterion"] = finding["success_criterion"]
    safe_write(output / "ballast-prioritized-findings.json", json.dumps({"window": [quality["event_window_start"], quality["event_window_end"]],
        "overall_status": "PARTIALLY READY", "basis": {"sessions": len(sessions), "completeness": quality["completeness"],
            "strict_window_events": strict.get("events"), "join_coverage": github.get("joins", {}),
            "exact_outcome_joins": 0, "semantic_question_precision": None},
        "ranking_note": "Rank uses observed frequency and confidence; potential savings is null where no defensible estimate exists.",
        "findings": findings}, indent=2))

    safe_write(output / "ballast-permission-recommendations.md", f"""# Permission recommendations

{anchor}

Observed in the strict window: {len(permission_logical):,} logical permission-class candidates versus {strict.get('event_types', {}).get('question', 0):,} raw question events of all classes. These are classifier outputs, not verified command approval requests or grant outcomes. **Recommendation: no broader standing permission from this evidence.** Owner: Ballast policy owners and bridgectl instrumentation. Confidence: high in the boundary, low in measured savings. Expected benefit of validation: identify narrow low-risk command classes without approval regressions. Security: retain one-time approval for sensitive operations. Success criterion: native request/decision capture and human labels demonstrate a narrow, repeatable, low-risk command class with no higher rejection/correction rate after a scoped policy change.

Most frequent logical permission fingerprints (private identifiers; wording withheld):

| Fingerprint prefix | Logical candidates |
| --- | ---: |
{permission_table}

Potential future scoped standing approvals must be evaluated by exact executable, arguments, working directory, environment and tenant, with explicit deny cases and expiry. Historical frequency alone is insufficient.
""")
    safe_write(output / "ballast-mcp-opportunities.md", f"""# MCP opportunities

{anchor}

Current historical telemetry does not contain structured MCP invocation IDs/results. The existing Bridge MCP already supplies authorized organization, session registry, history and diagnostics reads; the S3 archive supplies corpus evidence. The corrected {len(strict_logical):,} logical question candidates do not establish MCP opportunity frequency. No new MCP tool is justified solely by a repeated text phrase.

Candidate after structured validation: a tenant-scoped, paginated session-summary query if weekly manifest scans remain costly. Owner: Bridge. Effort: medium/high. Impact: query efficiency, currently unquantified. Confidence: low pending measured weekly run cost. Security: authenticate organization membership, expose aggregate metadata, never raw text by default. Success criterion: complete-session selection and 30-day queries without archive re-download, with cross-tenant denial tests.
""")
    safe_write(output / "ballast-hook-opportunities.md", f"""# Deterministic hook opportunities

{anchor}

Current archive does not record every hook execution or command result. The {logical_quality.get('duplicate_observations_strict_window', 0):,} grouped duplicate question observations include both terminal-supported and timing-only cases; they are capture artifacts, not proof of a safe hook opportunity. Ballast already has source rules for local autonomy, testing process and Git hooks; generated Claude and Codex rules derive from those sources.

Candidate: a read-only repository-context preflight hook that emits stable repo/branch/config metadata once at session start, if reviewed sessions show repeated discovery. Owner: bridgectl/Ballast. Effort: medium. Potential time savings: unknown. Confidence: low until structured command repetition is captured. Security: no secret values, no permissions changed, no auto-execution of write commands. Success criterion: fewer repeated discovery calls per complete session without higher error/correction rates.
""")
    session_by_key = {session_key(s): s for s in sessions}
    pr_lines = []
    for item in outcomes.get("details", []):
        linked = [session_by_key.get(session_key(a)) for a in associations
                  if a.get("repository") == item.get("repository") and a.get("pr_number") == item.get("pr_number")]
        earlier = bool(item.get("merged_at") and any(s and
            dt.datetime.fromisoformat(item["merged_at"].replace("Z", "+00:00")) <
            dt.datetime.fromisoformat(s["first_event_at"].replace("Z", "+00:00")) for s in linked))
        relation = "merged before referenced session; no outcome attribution" if earlier else "probable reference only"
        pr_lines.append(f"| {item.get('repository')} #{item.get('pr_number')} | {relation} | {item.get('commit_count')} | {item.get('workflow_conclusions')} | {item.get('bosun_review_count')} | {item.get('provider_output_mentions')} / {item.get('creation_phrase_hits')} |")
    pr_table = "\n".join(pr_lines) if pr_lines else "| No verified PR candidates | unavailable | — | — | — | — |"
    safe_write(output / "ballast-github-correlation-report.md", f"""# GitHub correlation report

{anchor}

{len(contexts):,} session-context events were exported. GitHub enrichment: {github or 'not run'}. Verified candidate PRs: {outcomes.get('candidate_prs', 'not checked')}. Join types distinguish exact starting identity from an outcome. A starting commit and timestamp proximity never establish a PR result. Explicit PR links in redacted provider output are classified probable only after GitHub API verification; quoted links may still be unrelated. CI, review and Bosun metadata belong to the verified PR, not necessarily to the telemetry session. No exact outcome association is claimed without structured session-to-PR/commit evidence.

| Verified PR candidate | Session relation | PR commit count | Workflow conclusions | Bosun review count | Output mentions / creation phrases |
| --- | --- | ---: | --- | ---: | ---: |
{pr_table}

The creation-phrase check is a bounded text heuristic, not a native `gh pr create` result. Across these candidates, {sum(item.get('head_sha_mentions_in_provider_output', item.get('head_sha_mentions_in_pr_url_output', 0)) for item in outcomes.get('details', []))} provider-output events contained a verified PR head SHA. No structured PR creation result or end commit was captured, so no session-to-PR outcome join is exact.

Historical Ballast `.rulesrc.json` can be read at a verified commit, but it is repository state rather than proof of the runtime rule load.
""")
    safe_write(output / "ballast-effectiveness-baseline.md", f"""# Ballast effectiveness baseline

{anchor}

{coverage}

Restricted local cache: `{data_dir}` (mode 0700). Raw and derived data remain outside Git. Use this same directory for incremental weekly runs; apply only explicit local retention cleanup.

The defensible baseline is capture and interaction volume, not a causal Ballast effect. There are {dict(turn_counts)} reconstructed interaction turns and {len(complete):,} complete sessions. Reliable CI/PR outcome attribution and actual Ballast runtime version are not yet available for a before/after comparison.

| Selected event-window measure | Original event count | Corrected derived count |
| --- | ---: | ---: |
| Questions | {strict.get('event_types', {}).get('question', 0):,} | {len(strict_logical):,} logical candidates |
| Grouped duplicate observations | not separated | {logical_quality.get('duplicate_observations_strict_window', 0):,} ({logical_quality.get('duplicate_observations_terminal_supported_strict_window', 0):,} terminal-supported; {logical_quality.get('duplicate_observations_timing_only_strict_window', 0):,} timing-only) |
| Answers | {strict.get('event_types', {}).get('answer', 0):,} | {logical_quality.get('answered_strict_first_question_window', 0):,} correlated to first question inside window |
| Permission candidates | raw event class not a request count | {len(permission_logical):,} logical classifier candidates |

The corrected cohort has {logical_quality.get('unresolved_complete_strict_window', 0):,} unresolved candidates in complete sessions and {logical_quality.get('unverified_strict_window', 0):,} candidates in open/incomplete sessions. Human-reviewed false positives remain unknown. Among complete sessions, {len(complete_logical):,} logical candidates yield a mean of {sum(per_complete_values) / len(per_complete_values) if per_complete_values else 0:.2f} and median {statistics.median(per_complete_values) if per_complete_values else 'unknown'} per session. Questions per agent-hour are not reported because active agent duration is not captured.

**PARTIALLY READY** for a one-week effectiveness analysis: tenant-scoped normalization and starting-commit verification work, while question classifier precision, native approval/tool outcomes, and exact session-to-PR joins are unavailable. Next steps are a privacy-controlled semantic review, authorized pseudonym mapping, and a separate native instrumentation phase for end Git snapshots and structured provider events. Do not infer savings from approval frequency.

Local analytics choice: the pipeline uses a compressed SQLite index for resumable, deduplicated event identity and JSONL for inspectable datasets. DuckDB can query these local JSONL files without production infrastructure; private Parquet conversion would likely reduce repeated scan I/O and support column pruning. DuckDB and Parquet were evaluated as options but were not installed or benchmarked in this run, so no performance or cost saving is claimed.

Weekly rerun: run `scripts/telemetry_history.py weekly` with the same organization, profile and restricted data directory, `--all-objects`, explicit UTC `--since/--until`, then `scripts/telemetry_questions.py`, `scripts/telemetry_github.py`, `scripts/telemetry_github_outcomes.py`, and `scripts/telemetry_reports.py`. Use `--bulk-sync` only for an initial empty cache. A late upload is discovered by a new full metadata listing; immutable cached objects are reused and affected sessions are recomputed. Preserve the original window definition across comparisons.
""")
    required_outputs = (*stage_outputs, *required_datasets, go_report)
    if (quality.get("full_archive_cached")
            and manifest.get("scan", {}).get("complete")
            and all((item.get("manifest_generation") or 0) == generation
                for item in (quality, logical_quality, github, outcomes))
            and all(path.is_file() for path in required_outputs)
            and all(earlier.stat().st_mtime_ns <= later.stat().st_mtime_ns
                for earlier, later in zip(stage_outputs, stage_outputs[1:]))):
        atomic_json(data_dir / "analysis_complete.json", {"status": "complete",
            "manifest_generation": generation,
            "window_start": quality["event_window_start"], "window_end": quality["event_window_end"],
            "completed_at": dt.datetime.now(dt.timezone.utc).isoformat()})
    return {"report_directory": str(output), "sessions": len(sessions), "questions": len(questions),
            "answers": len(answers), "join_summary": github}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", required=True)
    args = parser.parse_args()
    os.umask(0o077)
    print(json.dumps(render(args.data_dir)))


if __name__ == "__main__":
    main()
