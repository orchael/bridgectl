# Request-bound remote response (MAR-66)

Bridge may send a `respond` command only for an existing pending input request.
This is not a remote terminal or a generic task-submission API. Plain PTY
providers are unsupported. Codex app-server advertises remote response only
for a captured, current, single, non-secret input question. Structured command
approvals use the separate bounded decision path described below. Multiple-question forms are left for a later
typed response interface instead of guessing where one free-form answer belongs.

## Provider evidence

Real Codex 0.153.4 testing exposed an MAR-85 gap: a second WebSocket observer
receives thread status broadcasts but not the TUI owner's pending request.
The provider now puts a loopback WebSocket relay between the unmodified TUI and
its companion app-server. It forwards the normal protocol and observes the
owning connection's request IDs and question IDs. The active thread is bound to
the TUI's own non-ephemeral start/resume/fork RPC response; startup history
reads and ephemeral background work (such as title generation) cannot select
or replace it. Only one TUI connection may
use that relay. Responses are JSON-RPC results for the exact original request,
using the provider's structured answer map; no terminal bytes or new turns are
generated. The TUI continues receiving the provider's resolution notification.

The question field in the real protocol is `question`, not `text`. Requests
from unrelated threads are rejected. If status arrives before request metadata,
the later request adds its identity without inventing a new waiting state.
Quiet waiting no longer ends merely because no notification arrives in 60s.

`WriteInput` still does not resolve interaction state. Remote response likewise
leaves the pending request intact until a later provider transition; the provider
tracks submission separately to reject duplicate answers. A stale RPC answer can
never become a new terminal command or text for another turn.

## Writer ownership

`Supervisor.RespondToInput` validates text, active runtime and exact pending
request, then requires the existing writer slot to be empty. It holds the same
session lock used by attach/claim/stop for the bounded provider write (maximum
five seconds). Existing writers receive no eviction, demotion or interruption.
Callers must release their local writer before remote response is available.
Remote failures neither stop the session nor disable direct local input.

## Command identity and replay

The outbound control client's authenticated hello supplies its installation and
organization scope. A command must match both and carry a user, session,
pending request, action, UUID command ID and deadline. The allowed actions
are `respond` and `approve`; response text is at most 16 KiB and excludes
terminal control characters. Approval carries a decision enum instead of text.

Before invoking Supervisor, the client durably creates and fsyncs a mode-0600
claim in `bridge-control-commands`. It stores only a credential-keyed HMAC and
the result, never response text. Same-ID/same-payload retries return that result;
changed payloads conflict. A pre-write crash or ambiguous write retains an
`unknown` claim and never automatically resubmits. A second command ID for the
same already-submitted provider request is rejected independently by the
provider. Recovered sessions are not controllable.

The ledger is capped at 10,000 entries and fails closed if full or unavailable.
Retain it until retiring the installation state; do not delete claims to retry
an uncertain command. Credential rotation makes old fingerprints conflict rather
than risking replay. Local operation remains available even when remote delivery
or ledger persistence fails.

## Verification

Automated tests cover local writer conflict, runtime/request validation,
cross-installation/organization commands, changed payloads, malformed/oversized
text, restart replay, uncertain outcomes and the transport-acceptance invariant.

`MAR66_LIVE=1 go test ./internal/provider -run '^TestMAR66RealTUIWaiting$' -v`
runs the real TUI, reaches waiting input, submits a structured answer, rejects
a duplicate and requires authoritative working then idle.

For the full development-browser cycle, explicitly supply the enrolled
development credential file:

```
MAR66_BRIDGE_LIVE=1 MAR66_CREDENTIAL_FILE=/path/to/bridge-credentials.json \
  go test ./internal/provider -run '^TestMAR66BridgeLive$' -v -timeout 15m
```

That test creates a real Supervisor session, releases its bootstrap writer,
publishes state through `wss://control.bridge.orchael.dev/v1/control`, and waits
for the Bridge browser to respond. It never answers on the browser's behalf.
Use Bridge's opt-in `respond.spec.ts` acceptance test on
`https://bridge.orchael.dev`. Production endpoint defaults are unchanged.

Final repeat after thread-isolation fixes passed on 2026-09-25 with session
`mar66-live-184693b1-5603-40dc-b8e9-150bd1fd4f8c` and pending request
`call_6KRaUGsUuZgTnvvoSb0iXNSi`. Real background-thread traffic was present;
the main session remained selected. The browser response/retry test passed,
and the Supervisor required provider acknowledgement, idle and one dispatch.


## Second slice: structured command approvals

### Issue #361: exact review beyond the legacy summary

The 200-byte pending summary is a label for legacy clients, not a review
surface. A command whose full summary exceeds that cap remains unavailable to
the legacy `DecideApproval` path. A separate exact path may offer
`approve_once` and `reject` only when the request has a supported command
shape and the provider response contract permits one-time `accept` and
`decline`/`cancel`. Codex v0.174.0 permits an absent or null
`availableDecisions` list. In that case exact review uses the response
contract's `accept` and `decline`. An explicit list must offer `accept`
and at least one rejection. Exact rejection prefers `decline` regardless
of list order. It uses `cancel` only when that is the only offered
rejection, which interrupts the turn. The path also requires the complete
original command and absolute working directory. The complete scope must be
bounded and unchanged by redaction. Its request ID hashes the provider
frame; revision and digest are checked again against the live frame before
the one-time response. Provider acknowledgement remains separate from
delivery. No policy amendment or persistent decision is sent.

The exact path accepts up to 8 KiB of command, 2 KiB of working directory
and justification, 48 KiB of serialized scope, and 64 KiB of provider params.
It rejects duplicate or unknown provider fields, malformed input, additional
permission profiles, unknown managed-network shapes, non-command callback kinds,
and alternate execution environments. Documented parsed command actions and
proposed execpolicy amendments are validated and displayed as scope metadata;
plain `accept` never applies the proposed persistent policy. Unknown action or
amendment shapes remain unavailable remotely.

Codex 0.174.0's generated `CommandExecutionRequestApprovalParams` schema
defines `proposedNetworkPolicyAmendments` as an optional nullable array.
Only the exact path also accepts an empty array. Every entry blocks remote
approval, including a proposed deny rule. A non-null `approvalId` blocks approval.
A supplied environment must pass the executor checks below. An omitted `kind` defaults to
`command`. Other kinds, including `writeStdin` and `humanCommand`, stay
local. The current schema requires integer `startedAtMs`. Older requests
may omit it. A supplied timestamp must be a positive int64.

#### Desktop review rollout

These settings require a build containing this change. They are off by
default and have no effect in v1.14.1 or v1.14.2. A capable provider can
still decline a specific request. Neither setting authorizes a command.

Use a managed, single-tenant Linux amd64 test desktop with a private
persistent session database, an approved project and authenticated
providers. Use the managed interactive Claude hooks and structured Codex
app-server adapters. Omit the transport override. Pin the Codex executable
as described below. For an isolated acceptance desktop only, set the
following in the **daemon** user service drop-in.

```ini
[Service]
UnsetEnvironment=BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS
Environment=BRIDGECTL_VERIFIED_CODEX_APPROVALS=1
Environment=BRIDGECTL_CLAUDE_EXACT_APPROVALS=1
```

Drain sessions, reload the user service manager, restart bridgectl and
create fresh sessions. Reacquire the controller lease after a reconnect
and read the current request again. Never replay a decision against a
replacement request. For rollback remove the drop-in, ensure neither
switch nor the experimental flag comes from an environment file, then
drain, reload, restart and recreate sessions. Keep this off production
until a native canary has demonstrated one-time decisions, acknowledgement,
denial and recovery. Never enable unprotected mode or auto-answer requests.

* Codex verified mode requires the local peer proof for short and long
  commands alike. Missing executor evidence cannot fall back to the short
  summary. An explicit setting overrides the older DEV flag. Only the
  literal value `1` selects verified mode. Do not use the local review
  console concurrently with remote Codex review.
* Claude interactive mode can offer exact review above 200 bytes for a
  top-level Bash command with only command and optional description.
  The single-line command, absolute working directory and description
  limits are 8192, 2048 and 512 bytes respectively. Unsupported options,
  ambiguous inputs and sensitive details stay local, even for short labels.
  `BRIDGECTL_CLAUDE_REMOTE_APPROVAL=0` still overrides the opt-in.
  A hook write receipt proves delivery only. Check native execution or
  denial separately. Claude SDK mode cannot answer approvals.
  The native test uses Claude Code 2.1.332 with
  `CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1` in its environment. A visible
  inline title or a local draft can prevent subsequent input. Keep the
  composer empty and never clear an unverified draft automatically.
* Neither Bridge enrollment nor a controller lease delegates review.
  Routine activity must fit an existing sandbox or separately authorized
  connector. A command prefix, including `git` or `gh`, cannot establish
  that the operation is safe. Sensitive approvals still require review
  of the complete request and explicit consent for that one decision.

#### Verified local executor for exact review

The verified path accepts a local designation only from a verified
Linux amd64 app-server peer. Codex 0.174.0 reserves the built-in local
executor, rejects remote registrations under that designation, and copies
the prepared command's environment into its approval. See the pinned
[environment manager](https://github.com/openai/codex/blob/2d42293d1d32079068f1e4ed8aa70fdbf146ec01/codex-rs/exec-server/src/environment.rs#L302-L345)
and [command approval](https://github.com/openai/codex/blob/2d42293d1d32079068f1e4ed8aa70fdbf146ec01/codex-rs/core/src/tools/handlers/unified_exec/preparation.rs#L133-L149).
A ready status, matching path, thread settings or user agent cannot prove locality.

Both direct and relay paths inspect the private upstream Unix socket used for
the WebSocket upgrade. Codex publishes an [absolute rendezvous link](https://github.com/openai/codex/blob/2d42293d1d32079068f1e4ed8aa70fdbf146ec01/codex-rs/app-server-transport/src/transport/unix_socket.rs#L325-L368)
to a socket in its [protected directory](https://github.com/openai/codex/blob/2d42293d1d32079068f1e4ed8aa70fdbf146ec01/codex-rs/uds/src/daemon_directory.rs#L12-L38).
Linux reports the bound address of that socket. Derive it independently
from the effective UID and SHA-256 of the canonical session directory
joined with `app.sock`. Require the exact link and bound address, owner-only
directories (0700), and a single-link socket (0600). Check ownership and
file identity across the dial and again on liveness checks. Diagnostics
expose fixed failure categories only.

The peer must match the daemon UID and PID, mount and
user namespaces. Linux SO_PEERPIDFD must be available. The executable pin is
the uncompressed SHA-256 recorded in the [0.174.0 release](https://github.com/openai/codex/releases/tag/rust-v0.174.0)
`codex-x86_64-unknown-linux-musl.sigstore` Rekor entry. Independently check
the bundle digest `9911ebf167543796fe2cc6e97b87efc84217174f4c8b1c15021a83781ea88ebf`
and review the executor contract before changing the pin.

The default repo DEV configuration uses the package dependency (0.175.0),
which intentionally fails this 0.174.0 pin. For an isolated
Linux amd64 verification environment only, use
[`bridge-codex174.yaml`](../internal/codexapp/testdata/bridge-codex174.yaml)
as the private state directory's `bridge.yaml`. Use a disposable container
with fresh HOME and BRIDGECTL_STATE_DIR, no host PID namespace, sockets,
credentials or state, and a scratch project at `/work/fixture`. Provision
the independently verified uncompressed release executable read-only at
the exact versioned, digest-qualified path in the fixture. No package
wrapper or fallback is configured. The verifier still checks the bytes
of the connected peer. The hosted configuration test checks the path and
pin without installing or launching a provider.

A successful correlated turn/start reply on the current owner connection
must bind the session, thread, task, prompt and turn generation. Long reviews
deny missing selections. A verified request displays a fixed executor
classification instead of provider identifiers. Its digest covers the raw
request digest, classification and scope, correlation fields and a fresh
nonce. Reads and decisions recheck the live peer, executable, turn, approval
state and captured detail. Reconnects require a new correlated turn.
If the approval arrives first, a read may recheck one bounded pending frame
after the matching acknowledgement. The prior incomplete digest cannot
authorize the refreshed review. A structured execpolicy option must match
the displayed proposal exactly and is never offered or sent. Unknown or
mismatched options block review. No summary-only permission is added. This assumes a trusted OS and private launch directory, without
host compromise or injection into the provider process.

The authenticated `get_agent_pending_request` read
returns the full multiline command, cwd, scope, request ID, revision and
digest. Bridge marks the display `complete=false` if it must redact a field
or the encoded request exceeds 128 KiB. See the [v1 detail and lifecycle contract](approval-detail-v1.md). The interaction dispatcher repeats
that check before sending a decision. The human must review the entire
`complete=true`, `redacted=false` result and authorize the exact request.

The host never infers permission from length or a short label. It emits
non-sensitive reason codes such as `provider_decision_unavailable`,
`environment_id_present`, `invalid_started_at_ms`, `invalid_command_actions`,
`network_amendments_present`, `redacted_detail`, `detail_oversized`, and
`malformed_request`. Incomplete reads expose `reasonCode` and no decisions.
Older Bridge clients that only use a summary cannot approve long requests;
they remain local-approval only. A live Codex/Bridge end-to-end test of the
full human display, native one-time decision and provider acknowledgement is
still required before enabling this as an operational acceptance path.
Long exact approvals are therefore disabled by default. Only an isolated
development daemon may set `BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS=1` for
the human-reviewed acceptance cycle; installed services keep the flag unset.
A local command (even a short one) with both gates closed reports `experimental_disabled` and
offers no exact remote decision. The short legacy path retains its own
summary-bound checks outside verified mode.

`Supervisor.DecideApproval` takes the session lock like input responses, but
since 2026-11 it no longer requires the writer slot to be free. A structured
decision answers Codex's original approval request rather than writing to the
PTY, so it is allowed while the person's own terminal is attached. First answer
wins: whichever of the browser or the attached terminal answers first resolves
the request. A later local answer to the same RPC is dropped by the relay
instead of reaching Codex as a second response, and a later remote decision is
refused with `pending_request_mismatch`. Free-text input responses still
require the writer slot (`writer_conflict`), because they would compete with
keystrokes. The command adapter accepts only
`action: "approve"` with empty text and `decision: "accept" | "cancel"`. These
mean approve once or reject and stop the turn; persistent grants are unsupported.
The durable ledger binds the decision along with all existing command identities.
Unknown delivery is never automatically retried, and accepted transport does not
clear pending state.

The legacy Codex relay supports only complete, bounded command-execution approval
previews with a working directory. It validates owning thread, turn, item and
original JSON-RPC request identity; the public pending ID hashes all four.
Managed-network approvals are actionable only when `networkApprovalContext`
is exactly `{host, protocol}`, with a plain host name or IP literal and a
protocol of `http`, `https`, `socks5Tcp` or `socks5Udp`. The approval summary
then names both (`Run once with https access to github.com in /path: git push`)
and must fit the 200-byte cap. A context with extra fields or unexpected
characters stays non-actionable, so the browser never approves a scope it
doesn't display. `accept` approves once, and proposed network policy amendments
are never applied. Additional permission profiles, file changes and legacy
schemas remain non-actionable. `availableDecisions`, when provided, must
include both `accept` and `cancel`. The exact original RPC receives a structured
`{decision}` result; no terminal bytes or new turns are created. A local TUI
response makes remote submission ineligible before it is forwarded, while local
operation continues to use Codex's own resolution rules.

Non-actionable command approvals still name the command. Until 2026-11 their
summary was always the generic "Approval required in Codex", so Bridge users
couldn't tell what they were attaching to approve. The summary is now an
informational label with a reason prefix: "Needs network access", "Needs extra
permissions" or "Approve in Codex". The command comes next, then the working
directory (`Needs network access: git push origin x · in /path`). Whitespace is
collapsed and control characters removed. Everything fits the 200-byte cap: the
command is placed first so it survives truncation, and a long working directory
is shortened from the left (`· in …/most/specific/dir`). It never uses the actionable
"Run once in" wording. The legacy `structured_approval_supported` interaction
capability remains false for exact-only long requests. Exact approval availability
comes from the authenticated `GetAgentPendingRequest` detail: a complete,
unredacted display with `approve_once` and `reject` in `availableDecisions`.
File-change and permission-grant approvals, which
carry no command, keep the generic label. The exact path discloses full bounded
detail only through the authenticated session-scoped read.
Covered by `TestApprovalSummaryAlwaysNamesTheCommand`.

Issue #361 hardens the public approval identity to include a SHA-256 digest
of the complete provider request body and method, as well as the owning thread,
turn, item and RPC ID. If Codex revises a command or scope while reusing those
IDs, a decision for the previous version is rejected as stale. The digest is
only an identity binding; the full command and scope are read from the live
provider request through the bounded exact path above.

New instructions now use `turn/start` only when Codex reports the thread idle.
An active turn returns `pending_request_mismatch` instead of implicitly using
`turn/steer`. The provider adapter also exposes `turn/interrupt` for the exact
active turn. Its RPC response confirms cancellation was requested; the later
`turn/completed` event with status `interrupted` confirms the outcome. Bridge
#93 still needs an MCP tool and session capability gate for interruption.

Run a real development approval cycle with `MAR66_BRIDGE_LIVE=1`,
`MAR66_APPROVAL_LIVE=1` and the existing `MAR66_CREDENTIAL_FILE`, then use the Bridge
approval Playwright test. Set `MAR66_APPROVAL_DECISION=cancel` for the rejection
cycle; cancellation may transition straight to idle. Credentials must not be
printed or committed. Unsupported approval requests remain locally actionable.

The 2026-09-26 real Bridge browser acceptance exercised both `accept` and
`cancel` with Codex 0.153.4. Sessions `mar66-live-6d5895fd-212a-4bc0-9406-f19a4d450b62`
and `mar66-live-44729ab3-85df-4a69-996d-085ebe3b3e82` respectively reached
waiting-for-approval, received the remote decision, and emitted authoritative
working/idle transitions. Both harness runs passed and asserted one dispatch
including the browser's identical-command retry. See the paired Bridge PR #18
for UI/audit evidence; bridgectl PR #254 contains the provider path.

## Direct structured recovery

See [local review and recovery](codex-local-review.md) for the foreground
operator console, its trust boundary, safe cancellation and independent
native DEV acceptance with the remote gate closed.
