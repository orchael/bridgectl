# Agent control protocol 1.0: Bridge integration draft

This is the target contract for bridgectl #361 and Bridge #93. **It is not yet
implemented end to end.** The current gRPC service now exposes
`GetAgentCapabilities` and `InterruptTurn`; the existing Bridge control-plane
protocol remains v1 and has not negotiated this event protocol. Do not expose
the examples as working MCP tools until both sides pass contract tests.

## Ownership and negotiation

Bridgectl owns the provider process, its turn and pending request state, and
the event sequence. Bridge owns tenant authorization, policy, controller leases,
task orchestration, audit and MCP tools. A controller first reads capabilities
for a session. Unknown versions or missing flags fail closed. `control_level`
is `observation_only`, `partial`, or `full`; the booleans and each pending
request's available decisions are authoritative over this summary label.

Current gRPC capability fields are in `proto/bridge/v1/bridge.proto`. Each
execution mode reports only its actual support. The Codex TUI relay is
`partial`: it supports idle-only `turn/start`, one non-secret question, a
subset of exact command approvals, turn interruption and a bounded final
result. It does **not** claim durable structured event replay, session resume,
or the full assistant-message stream. Plain PTY modes remain observation-only.
The JSON fixture at `internal/server/testdata/agent-capabilities-codex-v1.json`
is a Bridge-consumable capability negotiation example and is checked against
the generated protobuf JSON schema.

## Target request envelope

Every mutating request has `protocolVersion: "1.0"`, `sessionId`,
`controllerId`, `idempotencyKey`, `taskId`, `expiresAt`, and an authenticated
Bridge lease binding. Bridge must authorize the tenant, installation, session,
task and exact operation before forwarding. Bridgectl must atomically claim
the idempotency key before provider I/O. A duplicate with identical content
returns the prior outcome; a changed payload returns `idempotency_conflict`.
After uncertain delivery, never automatically re-submit.

`SendPrompt` additionally carries `promptId`, UTF-8 `content`, `submittedAt`,
and optional `executionDeadline`. It is a new turn and requires an idle,
ready session and no competing local writer. A busy session returns `busy`;
it is never implicitly steered. `AnswerQuestion` carries `requestId`,
`requestRevision`, `requestDigest`, and a typed single-choice, multiple-choice
or free-text answer. `DecideApproval` carries the same binding plus a decision
of `approve_once` or `reject`. The adapter maps these to the provider's exact
request protocol and never sends terminal keystrokes or persistent grants.
`InterruptTurn` carries `turnId` and means cancel that turn, not stop the
session. The current gRPC `GetSession` response includes `activeTurnId`, and
the outbound Bridge session update includes `active_turn_id`; Bridge #93 must
persist and expose the latter before forwarding interruptions. `StopSession`
remains a separate lifecycle operation.

## Target event envelope

```json
{
  "protocolVersion": "1.0",
  "eventId": "018f0000-0000-7000-8000-000000000001",
  "sequence": 42,
  "sessionId": "a9c0b3e2-833f-4357-b514-7bf4fcdfda51",
  "provider": "codex",
  "taskId": "task-123",
  "promptId": "prompt-456",
  "turnId": "turn-789",
  "requestId": "",
  "timestamp": "2026-12-10T00:00:00Z",
  "source": "provider",
  "type": "turn.completed",
  "payload": {"status": "completed", "resultAvailable": true}
}
```

`source` is `provider` for an authoritative provider frame, `bridgectl` for
local acceptance or process state, or `observation` for a derived hint. A
client must not treat an observation as provider acknowledgement. Payloads
are bounded, redacted, and never contain hidden model reasoning, raw secrets,
or an unlimited transcript.

The vocabulary is: `session.started`, `session.ready`,
`session.disconnected`, `session.reconnected`, `session.stopped`,
`prompt.accepted`, `prompt.delivered`, `prompt.acknowledged`, `turn.started`,
`turn.completed`, `turn.failed`, `turn.interrupted`, `assistant.message`,
`assistant.message.delta`, `tool.started`, `tool.completed`, `tool.failed`,
`question.requested`, `question.answered`, `question.expired`,
`approval.requested`, `approval.approved`, `approval.rejected`,
`approval.expired`, `response.delivered`, `response.acknowledged`,
`response.failed`, `agent.error`, `agent.stalled`, and
`capabilities.updated`. `GetEvents(afterSequence, limit)` returns at most
the configured bound, `oldestSequence`, `lastSequence`, and `gap`. A gap
requires snapshot reconciliation. An event ID deduplicates retries; a
sequence orders events within one session and survives bridgectl restart.

## Independent state axes

Session: `starting → ready ↔ working`, with waiting states, `disconnected`,
`stalled`, `failed`, `stopping`, and `stopped` as distinct outcomes.
Prompt: `accepted → delivered → provider_acknowledged → running → completed`,
with `failed`, `cancelled`, or `delivery_unknown` alternatives.
Turn: `starting → running → completed | failed | interrupted`.
Pending request: `open → delivered → acknowledged | rejected | expired`.
External task: Bridge-owned and independent from a completed turn.

Provider acknowledgement requires a matching provider RPC result or event.
Socket write success is only delivery. A `turn/completed` status of `failed`
or `interrupted` is never task completion. An interrupted turn becomes ready
for another prompt only after the provider reports a usable idle state.
The current Bridge command result now includes `provider_acknowledged`. It is
true for the Codex `turn/start` and exact-turn `turn/interrupt` paths only when
the corresponding RPC result was received; pending answers and approvals
still require a later provider resolution signal. Bridge #93 must not treat
the existing `status: "accepted"` alone as provider acknowledgement.

## Error codes and recovery

`unsupported`, `unsupported_protocol`, `busy`, `writer_conflict`,
`stale_request`, `request_digest_mismatch`, `idempotency_conflict`,
`expired`, `invalid_answer`, `controller_conflict`, `session_unavailable`,
`delivery_unknown`, `event_gap`, and `ledger_unavailable` are stable
machine-readable outcomes. Transport failures are not translated into a
provider rejection. The existing control command ledger provides a durable
at-most-once claim for `instruct`, `respond`, `approve`, and `interrupt`, but
does not yet persist prompt lifecycle or event replay.

## Example supervision flow

1. Bridge authorizes a controller and acquires one task-scoped lease.
2. It starts a session, reads capabilities, and submits a unique prompt while
   the session is ready. `prompt.accepted` only confirms bridgectl's claim.
3. It waits for `prompt.acknowledged` or queries prompt state after a lost
   connection. It never blindly retries a `delivery_unknown` prompt.
4. It reads ordered events. For a question or approval, it inspects the exact
   request, revision, digest, choices, cwd and permission scope, then sends a
   request-bound answer or approve-once/reject decision under the lease.
5. It distinguishes response delivery from provider acknowledgement. A stale
   request is reconciled from current pending state.
6. If work must stop, it interrupts the active turn, waits for the
   `turn.interrupted` provider event and a ready session, then may send a new
   prompt. It stops the session only when the external task is finished or
   cancelled.

Bridge #93 needs new MCP tools or extensions to expose this contract,
per-session capabilities, exact pending-request details, task-scoped lease
ownership, durable event checkpointing and gap handling. Its persistent
supervisor and policy engine stay in Bridge. No bridgectl component should
make LLM-based supervision decisions.
