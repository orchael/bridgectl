---
title: Remote graceful session stop
---

# Remote graceful session stop

Bridge can request a graceful stop over the enrolled bridgectl daemon's outbound
control WebSocket. The request uses the local `StopSession` RPC with `force=false`;
there is no remote force-kill operation. This contract is proposed in bridgectl
[PR #334](https://github.com/orchael/bridgectl/pull/334) for MAR-329.

## Compatibility and rollout

The minimum compatible bridgectl version is **v1.10.0**, the planned minor
release containing PR #334. Before that release is published, no released
version supports this operation. Do not infer support from a version string alone:
Bridge must see `stop_session: true` in the installation's current `hello`
capabilities on an authenticated connection. A disconnected installation, or
one without that capability, must return a structured unsupported/offline
result without sending a stop command.

1. Approve and merge #334 through its normal review policy, then publish a
   bridgectl release. Do not include this change in an earlier Bridge rollout.
2. Install that release on the intended machines and restart their daemon when
   required to load the new binary. Confirm that each machine reconnects and
   advertises `stop_session: true`.
3. Deploy the Bridge-side MCP dispatcher with organization, installation,
   session, and user authorization plus any required human approval. Enable
   the tool only for installations that report support.
4. Exercise a real session through Bridge, including replay and a disconnected
   installation, before treating MAR-329 as complete.

## Control message

Bridge sends a protocol v1 `stop_session` envelope on the authenticated
installation connection. Its payload is:

```json
{
  "command_id": "<UUID>",
  "organization_id": "<UUID>",
  "installation_id": "<UUID>",
  "user_id": "<UUID>",
  "session_id": "<UUID>",
  "expires_at": "<RFC3339 timestamp>"
}
```

The command ID is an idempotency key. Bridge must authorize the caller for the
exact organization, installation, and session before sending. bridgectl checks
that the organization and installation match the `hello_ack` identity for this
connection, validates the IDs, and accepts only a short-lived expiry (at most
30 seconds ahead). It persists an HMAC fingerprint and initial `unknown` result
before dispatch. A repeat of the identical command returns the stored result;
the same command ID with different fields is rejected with
`idempotency_conflict`. The ledger must persist across daemon restarts. Do not
delete its records while Bridge might retry a command ID.
Stop claims use a separate durable `stop-claims` ledger under the control
command directory. It is capped at 10,000 records so stop traffic cannot
consume the ordinary command quota without bound. When the stop ledger is full,
new commands receive `ledger_full`; existing command IDs remain replayable.
The capability is evaluated during `hello`, so a connected Bridge may still
see the earlier advertisement until the next handshake, when bridgectl no
longer advertises it. To recover capacity, first establish with Bridge that
specific old command IDs can no longer be retried, then archive and remove
only those claims under an operator-controlled maintenance procedure and
reconnect. Adding disk space alone does not change the 10,000-record limit.

The reply is `stop_session_result` with `command_id`, `status`, and optional
`code`. `accepted` means the local stop request was accepted, **not** that the
process exited. Explicit validation, authorization, availability, and rate
limit failures are `rejected`; no installed stop handler is `unsupported`.
An expired request is `rejected` with code `expired`. A timeout, lost connection,
or ambiguous local delivery is `unknown` with code `delivery_unknown`. Bridge
must never issue a new command ID automatically to resolve an unknown result.

After `accepted` or `unknown`, Bridge must reconcile the exact session's
authoritative lifecycle state from `session_stopped` or a fresh
`session_snapshot` after reconnect. A terminal `stopped` or `failed` state
confirms only the supervisor's lifecycle classification. Recovered-session
stopping can reach `stopped` after signaling without proving process exit, and
descendants can escape ordinary process-group termination. To claim that the
execution tree actually ended, Bridge needs separate, protected host-side
termination evidence for that exact session; this control protocol does not
provide such a receipt. Until that evidence exists, report the supervisor's
terminal state precisely and keep actual termination unverified. If no
terminal state arrives, report the stop as pending or unknown. A human may
choose a later action after inspecting the current session and host state.
