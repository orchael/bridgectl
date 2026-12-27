# Proposal B: native provider instrumentation

Status: **proposal only**. The historical-analysis PR does not install hooks, change permissions, emit new production events, or alter retention.

## Version and native surfaces reviewed

The local versions inspected on 2026-12-10 were Claude Code `2.1.126` and Codex CLI `0.175.0`. Before implementation, pin and test the actual runtime versions used by bridgectl. The [Claude Code hooks reference](https://code.claude.com/docs/en/hooks) documents `SessionStart`, `PreToolUse`, `PermissionRequest`, `PostToolUse`, `PostToolUseFailure`, `InstructionsLoaded`, `PreSkillShellCommand`, and end events. `PermissionRequest` may lack `tool_use_id`; ambiguous joins must stay ambiguous. `InstructionsLoaded` observes loaded `CLAUDE.md` and `.claude/rules` files, but direct `AGENTS.md` loads through Project instructions are excluded. `PreSkillShellCommand` requires Claude Code **2.1.332 or later**, so it cannot be assumed available on the inspected 2.1.126 binary.

The [Codex app-server protocol](https://developers.openai.com/codex/app-server) exposes item start/completion, `commandExecution` exit/status/duration, `mcpToolCall` server/tool/status, `thread/tokenUsage/updated`, approval requests and `serverRequest/resolved`. Its generated schema is version-specific. The [Codex hooks reference](https://learn.chatgpt.com/docs/hooks) also describes lifecycle and tool hooks, with trust review for non-managed definitions. Prefer the existing bridgectl app-server adapter for structured Codex items; use hooks only for observations that adapter cannot provide. Never infer execution success from an approval response.

## Proposed backward-compatible event types

Keep the existing Bridge ingestion envelope and S3 storage. Add optional, bounded v2 payloads with stable event IDs, sequence, native request/item/turn IDs where present, `provenance`, `provider_version`, `instrumentation_version`, and `capture_quality` (`observed`, `correlated`, `ambiguous`, `omitted`). Older clients can ignore new kinds.

| Event | Minimal safe fields | Native evidence |
| --- | --- | --- |
| `tool_invocation` / `tool_result` | Tool kind, native ID, scoped executable or server/tool name, start/end, exit/status, retry group | Claude Pre/PostToolUse or failure; Codex item start/completion. Store no raw arguments/results by default. |
| `permission_request` / `permission_decision` | Native request ID if present, tool/item/turn IDs, request category, decision enum, actor kind, scope, timestamp | Claude PermissionRequest and guarded follow-up; Codex request/response/resolved. Separate requested, granted, executed and failed. |
| `token_usage` | Model, turn ID, input/output/cache counters, native source, observation state | Codex token usage notifications; Claude native usage only where supported by pinned API. Null means unavailable. |
| `mcp_tool_invocation` | Server/tool identifiers, native call ID, status/error class, duration, approval state | Codex `mcpToolCall`; Claude tool hooks with MCP tool metadata. |
| `hook_execution` | Hook ID/hash, event, duration, exit/timeout state | Native hook lifecycle or a bounded local wrapper. An exit code does not prove the agent followed guidance. |
| `skill_invocation` | Skill ID/version, native input/hook ID, observed load/execution state | Codex structured skill input where available; Claude skill events only on supported versions. Installed skill files alone are not invocation evidence. |
| `rule_access` | Rule ID/hash, load reason, provider event ID, observation state | Claude `InstructionsLoaded` when supported; never infer a read merely from installation. |
| `ballast_context` | Ballast runtime version, config hash, generated target hash, capture time | Read once at launch and on change; no config contents or secrets. |

Organization comes from authenticated collector credentials, never provider-supplied payloads. Persist raw events only in the existing authorized S3 prefix; any database projection remains numeric, enum or pseudonymous and links to immutable object IDs. Apply existing redaction, size, fragment and completeness policies. Hash low-entropy command arguments only with a tenant-scoped keyed digest if grouping is necessary.

## Acceptance tests and rollout

- Version-gated fixture tests for Claude 2.1.126 and any upgraded version; explicitly reject assumptions about `PreSkillShellCommand` below 2.1.332.
- App-server schema fixtures generated from the pinned Codex version; tests for request IDs, item completion, MCP status, usage updates, declined approvals, retries, interruption and missing IDs.
- Redaction and tenant-isolation tests for commands, tool inputs/results, paths, tokens, MCP arguments, and hook output. No raw text in aggregate reports.
- Duplicate, out-of-order, fragment, dropped-event and cumulative-checkpoint tests across old and new event kinds; older readers remain valid.
- Canary behind an opt-in switch on one authorized source. Compare structured counts to historical heuristics, capture drops and latency. Require no permission broadening and no cross-tenant reads. Disable the new adapters to roll back; retained S3 events remain readable.

Implementation order: bridgectl provider adapters and fixtures, Bridge contract compatibility, then controlled canary. This work belongs in separate PRs after the historical-analysis pipeline is reviewed.
