# Proposal A: engineering outcome attribution

Status: **proposal only**. This historical-analysis PR does not change Bridge ingestion, provider behavior, GitHub permissions, or production storage.

## Problem and boundary

Historical `session_context` can identify a repository pseudonym and starting commit, but a starting SHA is not an outcome. A PR URL in terminal output may quote an older PR. The next PRs should make task, Git, commit and PR associations explicit while keeping raw telemetry in the existing authorized, organization-prefixed S3 architecture.

## Proposed event contract

Extend the existing Bridge ingestion envelope with optional event types. Preserve the current envelope version, `event_id`, collector sequence, source identity, fragmentation, redaction and checkpoint rules. Old readers must ignore unknown event types while preserving payload extensions. A server derives organization from the authenticated collector; payload organization fields are not an authorization source.

| Event type | Bounded payload | Evidence and confidence |
| --- | --- | --- |
| `session_task_context` | Task system (`crew`, `linear`, `github`, `other`), explicit task ID, optional Crew run/step ID, origin (`launch_config`, `user_selection`, `client_api`) | Exact only when supplied by a structured launch or task API; text mentions are candidates. |
| `session_git_snapshot` | Phase (`start`, `end`), repository pseudonym, branch, HEAD SHA, dirty flag, capture status, observed time | Exact local state at that phase. Missing or detached state is recorded explicitly. |
| `session_commit_association` | Repository pseudonym, SHA, role (`observed`, `created`, `amended`, `pushed`), local evidence ID, GitHub verification state | A SHA in output is `observed`; authorship and push need independent evidence. |
| `session_pr_association` | Canonical repository, PR number, association source, verified head/base SHA, creation time, verification time | Exact outcome only for a structured creation result or verified session commit in the PR; URL mentions alone remain probable or ambiguous. |

Each new payload includes `instrumentation_version`, `provenance`, `capture_quality` (`observed`, `verified`, `ambiguous`, `missing`), and a stable correlation ID. Identity remains `(site, organization_id, source_id, session_id)`; derived GitHub joins retain that composite key. Null means unavailable, never observed zero.

## Collection and enrichment

1. At session launch, capture task context supplied to bridgectl and a bounded Git start snapshot from the actual repository root. Do not infer a repository from working-directory text. Resolve pseudonyms only through an existing authorized tenant mapping; do not publish the mapping or key.
2. At observed session end, capture a second Git snapshot. Record missing end snapshots for crashes, detached HEAD, repository changes and dirty worktrees. A `start..end` commit range is a candidate association, not proof each commit was produced by the agent.
3. Capture structured commit/PR results from authorized tools where available. Verify SHAs, PR IDs, creation time, branch/head relation and repository using read-only GitHub APIs. A PR merged before the session cannot be a session outcome.
4. After a verified PR association, enrich with GitHub Actions runs, CI conclusions, review states, Bosun reviewer identity and corrective commits. Keep review bodies and raw outputs in their existing systems; local projections store IDs, counts and states.
5. Join Crew run/step IDs only when launch metadata or an explicit Crew API supplies them. Timestamp proximity remains an investigative hint, not an exact join.

## Acceptance tests and rollout

- Contract fixtures for old and new event types, missing IDs, duplicate IDs, fragments, delayed uploads, and old-reader compatibility.
- Synthetic start/end commit cases: clean branch, detached HEAD, dirty worktree, force push, repository switch, no end snapshot, and a pre-existing PR.
- Negative cross-tenant mapping and GitHub association tests; no raw paths, tokens, command lines, prompt text or identity keys in aggregate projections.
- Read-only GitHub enrichment tests for rate limits, 404/403, multiple matching repositories, CI retries and Bosun reviews. Preserve `unavailable` when verification fails.
- Canary on one authorized source with a versioned feature flag. Success is measured by coverage of exact repository/start/end and exact task/commit/PR associations, plus zero cross-tenant leakage. Roll back by disabling the new event kinds; existing S3 objects remain immutable.

Implementation order: bridgectl task/Git capture, Bridge contract acceptance, then a separate read-only GitHub enrichment change. No production instrumentation is implemented in the historical-analysis PR.
