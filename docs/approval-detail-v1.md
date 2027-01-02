# Approval review for the v1.14.4 candidate

Related work includes [#411](https://github.com/orchael/bridgectl/issues/411),
[#412](https://github.com/orchael/bridgectl/issues/412), [#361](https://github.com/orchael/bridgectl/issues/361)
and [Bridge #116](https://github.com/orchael/bridge/issues/116).

## Complete detail

An authenticated Bridge controller reads GetAgentPendingRequest under its live
lease. Installation hello advertises `approval_detail_v1`. For a complete
non-null request, verify `detailVersion=1` and `detailSha256` before rendering.
Hash the complete request JSON object using SHA-256 and lowercase hex. Use
Go encoding/json Marshal on the received RawMessage to compact and HTML-escape
it without reordering members. The independent native digest is opaque.

For conditional retrieval, send the original sessionId, requestId, decimal
string revision, digest and detailSha256 together as control read parameters.
A stale or incomplete result cannot satisfy that address. Bridge must authorize
the lease before and after retrieval and compare a fresh complete copy before
dispatch. Never reconstruct evidence from summaries. Approve only the complete
human-reviewed command, cwd, scope and justification with an offered one-time
decision. Preserve the original request identity and idempotency key on retry.

Codex can repeat command text in commandActions and execpolicy suggestions.
The 8 KiB command bound and 200-byte legacy label remain separate. The
serialized scope may occupy 48 KiB within 64 KiB of params. The compact review
object is limited to 128 KiB inside the 240 KiB control reply budget. Oversize,
redaction, unsupported provider shape and expired evidence disable decisions.
Review locally or request a fresh, smaller native operation. Never split a
shell command to evade approval.

## Reconciliation and origin

Only the owning provider connection can resolve a specific RPC. Delivery is
distinct from acknowledgement and tool outcome. A delayed resolution may
finish an earlier receipt without removing its successor. A tool.failed event
carries item identity and kind without process output. A waiting or unknown
projection without a reviewable callback returns pending_unverified. Refresh
the live read and registry. A confirmed idle or working session may return
a complete null result. On reconnect, consult the durable receipt before
retrying. A recovered process cannot attest an earlier callback.

Manual adoption is observation-only. On the verified Codex relay, a native
TUI turn/start and matching provider result attest origin. The session
generation is scoped to that native turn and its following idle period.
Evidence expires after 30 seconds. A pending observation carries the native
choices and observationOnly=true. It leaves task and prompt blank. Bridge
must bind the observation to its owner, organization, installation, task,
lease and control generation. The ordinary decision path still requires a
real prompt ledger entry. Claude, resumed turns without proof, lost peers and
ambiguous turns require local handling or a fresh correlated turn.

## Scoped factory reads and provisioning

The separate factory_read_v1 dispatcher accepts Discover or Execute with
canonical Go JSON params. Execute uses the exact Request schema in
internal/factoryread and the same UUID as the control request. Plan.Digest
binds one compiled operation, method and HTTPS URL. No subprocess, shell,
git config, arbitrary headers, response text or redirects are used. The library
also compiles GitHub PR, ref and commit reads. The Linux daemon accepts only
one `dev_status` HEAD request to the fixed Desktops DEV root. Writes, builds, merges and deployments remain
outside this policy. A native shell callback is never converted into a plan.

Without a provisioned authority the daemon advertises
factory_read_v1=false. The host broker must supply the independently
reviewed policy and durable Authority, verify the live repository and lease,
hold authority through dispatch and drain admitted operations on revocation.
The DEV grant lasts at most five minutes and permits no GitHub credentials.
Discovery lists the exact
operations and expiry. Revocation drains an admitted operation. No evidence
from a shell may be signed as equivalent to an in-process read. Bridge's
native signed execution path requires a separately attested provider binding.

For desktopctl and Desktops, inspect the service's actual CODEX_HOME, provider
binary and managed launch flags. Native CLI settings do not transfer to the
bridgectl Codex home. Keep restricted networking and approvals. Provision the
verified pinned executor and private Unix socket before opting into
BRIDGECTL_VERIFIED_CODEX_APPROVALS=1 on a disposable DEV daemon. Never set
through project metadata. Keep Claude hook verification and native restrictions.
No production configuration change is included.

## Release hold

Record merged SHA, exact-head CI, independent Bosun verdict and DEV evidence
before release. Exercise both providers via Bridge MCP, including the three
factory scenarios, full Unicode detail, tampering, acknowledgement followed
by failure and replacement, local recovery, lease races and restart. Disable
the optional authority and revoke grants on rollback. Release and production
changes require separate owner authorization.

## DEV broker integration

The Linux service can opt in with `BRIDGECTL_FACTORY_READ_V1=1` and a separately
provisioned root broker at `/run/bridgectl-factory/authority.sock`. Keep the
socket in a root-owned private directory, authenticate the dedicated daemon
peer and isolate provider workloads from that identity. The daemon checks
the server UID with SO_PEERCRED before sending any data. No socket, opt-in
or supported platform means no capability. No broker is installed by this PR.

Use one canonical JSON brokerRequest with a trailing newline per connection,
write half-close and a brokerReply followed by EOF. Both messages are limited
to 32 KiB. Send the absolute UTC Deadline on every request. The earliest
control, broker and grant deadline bounds execution, including hold acquisition.
See internal/localserver/factory_linux.go for the field definitions.
`Discover` returns Allowed and the live Policy. `Current` revalidates that full
policy and returns Allowed alone. Both calls time out after one second.
`ExecuteDevStatus` takes Policy, Request and Plan, with an eight-second timeout
subject to earlier control and grant deadlines. The broker consumes the request
durably and executes the HEAD under the peer and revocation holds. It returns
Allowed and a sanitized Result containing the exact Plan and HTTP status.
Credential replies and the former Claim method are rejected. Never retry an
uncertain dispatch with a new ID. Use ServeDevRead with an independent
DevPeerHold and BindDevStatus backed by protected synchronous storage.
The broker must reject reused IDs, revoked leases, policy replacement, wrong
generation, changed repository identity and connections from unauthorized
processes. Use the live session creation timestamp in UTC RFC3339Nano for
SessionGeneration. The launcher must resolve the repository independently.
The daemon rechecks the live prompt, turn, directory and session before and
after dispatch. Persist audit, claims and revocations across restarts.

The pending read returns pendingState pending, none or unknown. Include
detailSha256 on DecideAgentApproval for every versioned review. A supplied
hash is checked even for short approvals. Missing required or changed hashes
fail before any provider send.
