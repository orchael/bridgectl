# Agent control protocol 1.0 for bridgectl #361 and Bridge #93

This document describes the implemented bridgectl gRPC contract in
`proto/bridge/v1/bridge.proto`. Bridge has not yet implemented matching MCP
tools. The provider-specific communication mechanisms and their limits are in
`agent-control-capabilities.md`.
The protobuf JSON examples in `internal/server/testdata/agent-control-v1.json`
are parsed by the contract test and can be consumed by Bridge tests.

## Ownership and authorization

Bridgectl owns the agent process, normalized events, exact pending requests,
and at-most-once command ledgers. Bridge owns tenant authorization, delegated
scope, controller leases, the external task lifecycle, audit, persistent
supervision and MCP tool exposure. Existing gRPC authentication and session
authorization protect every new operation. Bridge must grant one controller
lease per session/task before it forwards mutations and must audit each
approval. Bridgectl serializes competing mutations under its session lock and
atomic ledger claim. A local terminal writer blocks prompt and question
submission. It never loses an existing local writer to a remote controller.
Local input during a remotely submitted interactive turn invalidates remote
turn correlation and emits `agent.error` with `code=local_takeover`; Bridge
must treat the earlier turn's result as unknown until reconciled.

A client calls `GetAgentCapabilities` on each session, checks
`protocol_version == "1.0"`, and consults each boolean. `control_level` is
informational (`observation_only`, `partial`, `full`); a false flag or a missing
pending decision always wins. The current providers are partial. Ordinary
Claude Code PTY sessions also advertise translated capabilities when their
session-local hooks and bounded terminal emulator are active. A waiting
indicator alone does not authorize a remote response.
Codex default mode advertises structured questions only when the execution
host explicitly enabled `default_mode_request_user_input` or the provider has
raised a supported typed question in that session. Bridge should refresh
capabilities after an interaction change.
Before starting a structured session, clients must require
`Health.supports_structured_launch=true`. Older daemons do not interpret the
execution mode option and must be rejected before `StartSession`.

## Operations

| gRPC operation | Contract |
| --- | --- |
| `GetAgentCapabilities` | Actual adapter, execution mode and session capability flags. Unknown versions fail closed. |
| `GetSession` | Existing session state plus active turn ID. Turn completion is distinct from Bridge task completion. |
| `SendAgentPrompt` | Requires session ID, unique prompt ID, task ID, idempotency key, UTF-8 content, optional deadline. Only accepted while ready and unowned by a terminal writer. Busy turns are never silently steered. |
| `GetAgentPrompt` | Persistent status lookup after a lost RPC response; excludes prompt text. |
| `GetAgentPendingRequest` | Live provider request with ID, revision, digest, type, choices or exact command, cwd, scope, reason and decisions. Raw details are not persisted. |
| `AnswerAgentQuestion` | Request ID, revision, digest, typed repeated answers and idempotency key. Validates choice/free-text/multiple-choice shape. |
| `DecideAgentApproval` | Exact request binding plus `approve_once` or `reject`; no persistent grant. |
| `GetAgentEvents` | Bounded replay after a session-local cursor, with oldest/last/next and explicit gap. |
| `GetAgentTurnResult` | Exact-turn status and bounded redacted user-visible final text reconstructed from retained events. Reports an event gap; returns `unknown` when provider ownership is lost before a terminal turn event; does not imply external task completion. |
| `InterruptTurn` | Exact active turn ID; does not stop the process. |
| `StopSession` | Existing stop operation, separate from turn interruption. |

The session's provider execution mode is selected with `execution_mode` in
`StartSession.agent_opts`; the CLI exposes `--mode structured`. The public
provider name stays `codex` or `claude`. Permission presets are independent.

## Example requests

```json
{"sessionId":"a9c0b3e2-833f-4357-b514-7bf4fcdfda51","promptId":"c8d2f0e8-15b7-4b59-a0be-8be1f4014695","taskId":"bridge-task-17","idempotencyKey":"bridge-command-33","content":"Review the tests and propose a fix."}
```

`SendAgentPrompt` returns `status`, `turnId`, `code` and `submittedAt` in
`AgentPromptState`. The first durable claim is `accepted`. Before provider I/O
it becomes `delivery_unknown`; a successful local handoff becomes `delivered`.
A matching Codex `turn/start` result or evidenced SDK consumption becomes
`provider_acknowledged`; provider turn events advance to `completed`,
`failed` or `cancelled`. A network timeout can leave `delivery_unknown`. Never
blindly resubmit: `GetAgentPrompt` or `GetAgentEvents` may reconcile it, and an
identical retry returns the prior ledger entry without a new provider call.
A changed payload or reused idempotency key is a conflict.

```json
{"sessionId":"a9c0b3e2-833f-4357-b514-7bf4fcdfda51","requestId":"request-8","revision":1,"digest":"646d...64-hex-characters...","decision":"approve_once","idempotencyKey":"bridge-decision-99"}
```

`DecideAgentApproval` and `AnswerAgentQuestion` return `accepted`,
`delivery_unknown`, `delivered`, `provider_acknowledged` or `rejected`, a code,
and `providerAcknowledged`. The digest is SHA-256 over the adapter's exact
provider request, including command and scope; request revision begins at 1.
Only one decision/answer can claim a request. A duplicate with identical
content returns its saved outcome. A different controller's response conflicts.
A successful transport write is delivery, not provider acknowledgement.
Codex's `serverRequest/resolved` is authoritative acknowledgement. Claude
SDK's callback handoff is only delivery unless later SDK evidence is available.

## Event envelope and retention

```json
{"protocolVersion":"1.0","eventId":"018f0000-0000-7000-8000-000000000001","sequence":42,"sessionId":"a9c0b3e2-833f-4357-b514-7bf4fcdfda51","provider":"codex","taskId":"bridge-task-17","promptId":"c8d2f0e8-15b7-4b59-a0be-8be1f4014695","turnId":"turn-3","requestId":"","timestamp":"2026-12-10T00:00:00Z","source":"provider","type":"turn.completed","payload":{"status":"completed"}}
```

`source=provider` means an authoritative provider frame; `bridgectl` means
local acceptance or lifecycle; `observation` is an inferred signal;
`provider-hook` means a provider hook reported an observation through the
session-local bridgectl receiver. A hook is stronger evidence than a rendered
terminal frame but is not native provider acknowledgement. Consumers must
use `verification` and must not promote local or observational events into
provider acknowledgement.
Claude `Stop` final messages and `StopFailure` results retain
`source=provider-hook` and `verification=observed_transition`; neither is a
native provider frame. A confirmed idle terminal supplies the separate
observational turn-completion event.
The Bolt journal assigns a monotonic sequence within each session, deduplicates
by event ID, redacts string payloads, and stores at most 1024 events per
session. `GetAgentEvents` returns at most 128 per call. A cursor below the
retained oldest sequence sets `gap=true`; Bridge must reconcile state and
must not assume omitted events. The Claude sidecar also has a 256-event ring;
if its poller falls behind it records `agent.error` with
`code=upstream_event_gap`, disables replay capability and blocks further
structured control. `GetAgentTurnResult` reports `gap=true` and `unknown` for
any affected nonterminal turn. The journal persists after bridgectl restart;
provider callbacks do not. Prompt, answer and decision ledgers store digests
and metadata, never raw prompt or answer text. Per-session
ledgers have a 1024-entry cap and reject further mutations at the cap.
If the Claude SDK stream ends without an authoritative result, the adapter
emits an observational `turn.failed` and `agent.error`, clears its pending
request, and exits after allowing the poller to persist those events. The
prompt ledger records failure caused by process loss without claiming the
provider completed the turn. A deterministic local HTTP 400 rejection is
reported as an invalid prompt; transport uncertainty remains
`delivery_unknown` and is never retried automatically.
The Claude SDK poller journals `session.disconnected` when its health or event
endpoint becomes unavailable and `session.reconnected` only after both are
reachable again. These events have `source=observation` and
`verification=observed_transition`; they are not native provider
acknowledgements. A running turn has an unknown result during transport loss
until a terminal provider event can be replayed.
Claude SDK remote Bash approval is disabled and advertised unsupported. The
adapter denies Bash permission callbacks because Claude settings can override
`CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=1` in the child environment; without
effective cwd evidence, the exact operation cannot be bound to a remote
decision. The SDK child environment excludes the adapter's private
`BRIDGECTL_CLAUDE_SDK_*` control credentials. Question callbacks remain
available. Ordinary interactive Claude hook approvals are unaffected.

The event vocabulary is `session.started`, `session.ready`,
`session.disconnected`, `session.reconnected`, `session.stopped`,
`prompt.accepted`, `prompt.delivered`, `prompt.verified`, `prompt.acknowledged`, `prompt.failed`, `turn.started`,
`turn.completed`, `turn.failed`, `turn.interrupted`, `assistant.message`,
`assistant.message.delta`, `tool.started`, `tool.completed`, `tool.failed`,
`question.requested`, `question.answered`, `question.expired`,
`approval.requested`, `approval.approved`, `approval.rejected`,
`approval.expired`, `response.delivered`, `response.acknowledged`,
`response.failed`, `agent.error`, `agent.stalled`, and
`capabilities.updated`. Adapters emit only events for which they have
provider evidence; not every adapter emits every vocabulary member. Hidden
reasoning and unlimited raw transcripts are excluded.
The Claude SDK adapter emits complete bounded assistant messages after the
SDK assembles them. It does not persist text deltas: a credential split across
delta frames cannot be redacted reliably one frame at a time. Text exceeding
2048 UTF-8 bytes is replaced with an omission marker before it enters the
journal. Bridge must treat `assistant.message.delta` as optional.
The SDK adapter binds the first top-level assistant reply and terminal result
to the submitted user message UUID. Later top-level reply frames inherit
that turn binding; tool results require a recorded tool-use ID. Subagent
frames and unrelated results cannot complete the active prompt. It uses
the SDK's `terminal_reason` for interrupted results. Codex turn results use
only messages marked `final_answer`; an oversized final answer is reported
with an explicit omission marker instead of substituting commentary text.

## State and recovery

Session: `starting -> ready <-> working`, with `waiting_for_answer`,
`waiting_for_approval`, `interrupting`, `disconnected`, `stalled`, `failed`,
`stopping` and `stopped` as distinct states. Turn: `starting -> running ->
completed|failed|interrupted`. Pending request: `open -> delivered ->
acknowledged|rejected|expired`. External task: Bridge-owned; a completed turn
does not close it. A turn may accept another prompt only after the provider
reports ready. Network disconnection from Bridge is recoverable with journal
replay while bridgectl and agent keep running. Bridgectl restart preserves
ledgers and events but currently cannot reattach to the provider process; it
fails closed on further control and reports recovery unavailable. Uncertain
prompt or response delivery requires state reconciliation or human action.

Stable error concepts are `unsupported`, `busy`, `writer_conflict`,
`stale_request`, `idempotency_conflict`, `invalid_answer`,
`session_unavailable`, `delivery_unknown`, `event_gap`, and
`ledger_unavailable`. The gRPC API maps these to appropriate status codes;
`status`/`code` fields carry nonterminal delivery uncertainty. A provider
process termination is a session failure, not a Bridge network disconnect.
For Claude terminal translation, `prompt.delivery_unknown` can include
`code=hook_content_mismatch` or `code=terminal_delivery_unverified`, prompt
length and digest, PTY bytes written, whether Enter was sent, terminal
dimensions, observed composer length and digest, and `hook_prompt_form`.
These fields contain no raw prompt. A hook mismatch is retained as
`delivery_unknown` even if a delayed local PTY write reports `delivered`.

## Bridge #93 handoff

Bridge should expose MCP operations for capabilities, session state, send
prompt, pending request, answer question, decide approval, interrupt turn,
get events, get turn result and stop session. It should own task-scoped
controller leases, delegated authorization, audit and event checkpoints. On
reconnect, it reads the latest cursor and prompt/response ledgers before
issuing another mutation. On `gap` or `delivery_unknown` it reconciles with
snapshots or escalates. The existing Bridge `instruct` command must not be
used as a substitute for `SendAgentPrompt`. Bridge may add a persistent
supervisor separately; none runs inside bridgectl.

## Interactive translation and evidence (2026-12-12 revision)

Native structured execution is optional. The ordinary Claude Code session
uses the existing PTY, bounded `x/vt` emulator, and session-local Claude
hooks. The ordinary Codex TUI uses its existing app-server relay. Bridge
calls the same gRPC operations for each session and uses capabilities and
request details to decide which operations are available.

For a Claude prompt, Bridge should wait for `prompt.verified` before treating
the submitted text as exact. `prompt.delivered` proves only a terminal write;
neither event is native provider acknowledgement. A later `turn.completed`
and `GetAgentTurnResult` prove an observed result. A missing verification,
`prompt.delivery_unknown`, or an event gap requires reconciliation or human
takeover. Bridge must never blindly resubmit the same task with a new
idempotency key. Claude Code before v2.1.295 cannot block a timed-out verifier
hook, so bridgectl does not advertise or accept remote PTY prompts or turn
interruption on those versions. Bridge needs no provider-specific prompt parsing.

For Claude PTY prompt delivery, bridgectl requires an unowned writer slot, an
idle Claude hook report, a complete VT parser state, and a recognized composer
at the cursor between Claude's separator rows. A provider-rendered ghost
suggestion at the empty cursor is allowed only when bridgectl has no local
draft. Bridgectl arms a session-local exact-content guard, durably claims the
prompt, writes bracketed paste, waits for a stable recognized composer, and
sends Enter. The blocking `UserPromptSubmit` hook compares a keyed digest of
Claude's submitted `prompt` to the expected content before model execution.
For a collapsed paste it removes only one complete provider-added
`<pasted_content id="…">` frame with a matching closing ID, then compares
the expanded inner bytes. No other edits, trimming inside the frame, or
terminal-rendered substitutions are accepted.
The hook blocks a mismatch; Claude Code v2.1.295+ also blocks hook failure or
timeout with `onFailure=block`. Bridgectl requires that version, the blocking
hook in the final merged launch settings, and an observed `SessionStart` hook
before enabling remote PTY prompt control. It rechecks the settings before
each remote terminal action. Older or unrecognized versions keep ordinary local
interactive use and supported hook-based responses, but remote prompt and turn
control fail closed. A successful PTY write produces
`prompt.delivered` with `verification=terminal_write`. Exact hook content
verification produces `prompt.verified` with `source=provider-hook` and
`verification=observed_transition`; it is not native provider acknowledgement
because a later hook can still block the prompt. Visual composer length and
digest are diagnostic evidence, never an authorization substitute. If the
composer cannot be recognized before Enter, delivery remains unknown and
Enter is withheld. The `Stop` hook supplies a bounded
final assistant message as a completion candidate. Bridgectl waits for a
stable idle composer observed after the hook before emitting observational `turn.completed`;
another hook can still block the Stop and resume work. The interactive turn ID equals
the prompt ID as a local correlation key; it is not Claude's `prompt_id`.
Bridgectl tracks both identifiers and rejects stale provider hooks. Unknown
terminal state fails closed. A second prompt is refused while the correlated
turn is active.

`GetAgentPendingRequest` exposes one exact Claude Bash permission request or
one `AskUserQuestion` request at a time. Bash requests include command,
working directory, description, a one-command scope, revision, digest,
creation and expiration, and only `approve_once` or `reject`. The hook
decision never includes `updatedPermissions`. Question requests include
the original question, options, multi-select flag and free-text support.
The hook helper confirms that a response was written to its stdout; this is
delivery, not proof that Claude consumed it. Claude's local dialog remains
usable and may answer first. Multiple simultaneous questions and ambiguous
requests fail closed. The ordinary Claude subscription login is sufficient;
the Agent SDK and its API-billed credential are optional for structured mode.
The session-local response hook is enabled by default and can be disabled with
`BRIDGECTL_CLAUDE_REMOTE_APPROVAL=0` in the bridgectl server environment.

`AgentEvent.verification` is `native_provider`, `terminal_write`,
`observed_transition`, or `local`. Its meaning is independent of event type:
terminal input delivery must never be promoted to native provider
acknowledgement. `InterruptTurnResponse` adds `terminal_input_delivered` and
`verification`. A translated Claude `Ctrl+C` returns
`provider_accepted=false`, `terminal_input_delivered=true`, and
`verification=terminal_write`. On Claude Code v2.1.335+, a matching
`Interrupt` hook confirms `turn.interrupted` with observational verification.
On older versions, a fresh, stable empty composer or the exact remote prompt
restored in the composer can provide weaker observational confirmation, provided
the submitted prompt was hook-verified, no Stop candidate arrived, and no local
writer took over. Otherwise the outcome remains unknown and another remote
prompt is refused. Bridgectl clears only a restored draft whose digest matches
that exact cancelled prompt and verifies that the composer became empty before a new
remote submission. Changed or unrecognized drafts require human takeover.
Native Codex and SDK responses continue to use
`provider_accepted` where supported.

The legacy Bridge control-command interrupt path also carries
`terminal_input_delivered` and `verification` in its command result. Its
`provider_acknowledged` flag follows the exact operation receipt; a terminal
write leaves it false. A locally attached writer can take over a remote
Claude turn. Bridgectl records `agent.error` with `code=local_takeover` and
reports that turn's result as `unknown`. After a remote Bash rejection, the
hook's deny response only establishes delivery. A new prompt is blocked until
a fresh empty composer confirms the interrupted turn has settled. Claude may
report the denied tool as a `turn.interrupted` result; Bridge must not treat the
approval rejection as successful external task completion. Pending
Codex relay events retain request identity without command or question text;
Bridge retrieves those details from the live pending-request operation.
Expired controller contexts are checked after acquiring session, provider and
hook locks, before claiming a prompt, answer or decision, and immediately
before terminal paste, submit and interrupt writes. A context that expires
after a durable claim but before provider dispatch leaves a conservative
`delivery_unknown` ledger entry when cancellation is observed before the
call; Bridge must reconcile it before retry.

Bridge #93 should expose the same MCP tools for native and translated
sessions, use `verification` and delivery state in its UI and supervisor,
and never treat a terminal write as a provider acknowledgement. It should
check `GetAgentCapabilities` after reconnect, reconcile `delivery_unknown`
and event gaps before any retry, and require a human when an interactive
request or interrupt cannot be verified. The contract fixture includes a
terminal interrupt response and a native provider event.

## Bridge outbound exact interactions

The outbound hello advertises `agent_control_interaction_v1` only when the
read, prompt, and exact interaction callbacks and durable claim directory are
available. The installation still needs a provider session with the relevant
runtime capability. The host routes `AnswerAgentQuestion`,
`DecideAgentApproval`, and `InterruptTurn` through their existing typed RPC
implementations. Ordinary remote dispatch is denied for sealed sessions and
sessions bound to a scoped execution.

Bridge sends `agent_control_interaction` with the durable interaction ID,
operation, deadline, and exact protobuf-style IDs. Revision is a decimal
string. The host confirms the active task, prompt, and turn before dispatch.
Question and approval requests must also match request ID, revision, and
digest. The live pending-request display retains safe multiline details and
marks redacted or oversized views as incomplete. For Codex and Claude hook
questions, `justification` carries display-only question headers and option
descriptions in the same order as the selectable `choices` labels. Remote decisions are
refused when the exact view cannot be shown in full.

The host writes a durable claim before provider I/O. A repeated interaction
ID with the same validated input returns its prior receipt, while a changed
input conflicts. JSON key order and equivalent escaping do not change the
fingerprint; answer order does. A ledger-specific key survives enrollment credential rotation. Older
records replay only when their stored installation, binding and effect match. `GetAgentInteractionReceipt` reads by interaction, session, and
task ID and can surface a later native response acknowledgement from the
exact answer or decision ledger. It performs no provider mutation. A lost
response stays unknown until there is authoritative evidence. Interrupt
receipts report terminal input delivery separately from provider acceptance.
The exact turn result determines whether the turn ultimately interrupted.

For interactive Claude, the remote hook window closes at the
pending request's `expiresAt` (285 seconds from registration). The
helper then falls back to the provider's local dialog. The turn may
still be running. Expiry does not prove that an in-flight answer was
delivered or acknowledged. Reconcile its receipt rather than resend
it. A provider-created replacement question has a new identity and
requires its own explicit response.

Claude Code's manual-mode footer can identify the composer when it occurs
directly below its divider. Prompt input in this mode requires the empty
composer, the expected cursor position, idle hook evidence, and no local
writer. If the pre-input composer check conclusively refuses a prompt, the
host can persist `failed` with `terminal_not_ready_before_input` in the
bounded prompt ledger. That exact receipt survives duplicate submissions.
Ambiguous writes and missing receipts still require reconciliation.

Claude Code 2.1.296 shortens the manual-mode footer once the composer
contains a draft. Bridgectl recognizes the shortened footer only in the
populated composer at the bottom of the alternate screen. Before Enter,
bridgectl checks the stable draft against the exact requested bytes after
accounting for the displayed continuation indent, and requires the armed
submit hook to check the exact prompt. A mismatched draft leaves delivery
unknown and requires reconciliation.

Claude Code 2.1.296 can display an inline title after Stop. A fresh, stable
manual-mode frame with this title can corroborate completion only after an
exact hook-verified submission and a Stop with a final message, while idle,
without a local writer, dirty input or pending interrupt. The final answer
comes from the Stop hook. The title remains occupied for input and cannot
authorize a follow-up prompt or confirm an interrupt.

The Claude Code 2.1.296 manual-mode interrupt footer provides evidence of
active work only when it appears in the captured alternate-screen geometry.
It does not indicate prompt or Stop readiness. Typed interruption still
requires the matching turn, working hook state and exclusive input access.
A terminal interrupt write remains distinct from observed cancellation.

Claude 2.1.296 can leave its title in an occupied composer after a typed
interrupt. An exact turn can settle as cancelled when the authenticated
submit has a matching project transcript, the provider's main record chain
contains an exact abort and interrupt marker after the local write, and a
fresh stable interrupt screen corroborates the matching title. Missing
or ambiguous evidence keeps delivery unresolved. Cancellation does not
grant composer input or change the interrupt write receipt.

For a transcript-confirmed cancelled Claude turn, the next authorized
prompt may first recover the exact generated title under the input fence.
The provider's redraw shortcut preserves input. If a fresh stable redraw
still shows the same authenticated single-line title and cursor, one
line-editing shortcut may remove it. The cancellation ledger, transcript,
and writer ownership are rechecked before editing and a fresh empty
composer must be verified before any new paste. If evidence changes or
recovery fails, local intervention is required. Existing unresolved
dispatches cannot use this path. Claude's documented shortcuts are at
https://code.claude.com/docs/en/interactive-mode.

The Claude 2.1.296 multiline composer replay distinguishes visual soft
wraps from explicit logical newlines. A soft continuation adds one display
space, and a hard continuation adds two. The matcher consumes a hard
boundary only when the original prompt contains that exact LF, retains
all remaining whitespace byte-for-byte, and requires the armed exact
submit hook and stable composer before Enter. Unsupported display shapes
remain unresolved. The historical 290-byte prompt with a 298-byte
display is preserved as a regression fixture.

Codex final messages observed through both item completion and the completed
turn snapshot are reconciled using the provider thread, turn and item IDs.
Distinct item IDs remain separate journal entries even when their text agrees.
The completion snapshot can recover missing messages and carries the bounded
authoritative final result. Late notifications for another active turn cannot
settle it. Older notifications without item identity retain the legacy
fallback because their text alone cannot establish a duplicate.

Claude's native cancellation transcript can contain a thinking block
followed by an aborted text block with the same provider message ID.
Both records must belong to the same unbranched prompt chain, and the
later linked marker must confirm the abort. The stable idle interrupt
screen and exact title attribution requirements continue to apply.
