# Local-first Bridge control adapter

Implements MAR-71 against the merged control-plane contract from Bridge PR #16
(`docs/control-plane-v1.md` in the Bridge repo, protocol v1).

## Invariant

Bridge control is optional. bridgectl remains authoritative for local execution and must continue working when Bridge or the network is unavailable. A local Supervisor operation never waits for Bridge acknowledgement.

The control adapter does not send all agent data through Bridge. It synchronizes presence and session lifecycle, and supports authorized, capability-gated session operations including terminal access and session creation. Analytics continues through the durable telemetry collector, over a separate connection, with independent failure modes.

## Remote session creation

An enrolled, running daemon advertises `start_session` over its outbound
control connection. An authorized Bridge user can select that installation and
request a provider, project ID, and directory on the daemon's machine. The
daemon calls its existing StartSession implementation, including configured
allowed paths, provider fallback and session limits. No incoming port is
required. Bridge access does not replace the provider's own authentication.

Each request has a unique command ID and session ID. Before starting, the
daemon stores an HMAC fingerprint and an unknown claim in its private control
command ledger. Replaying the same command returns the saved outcome without a
second start, including after a restart. A crash or timeout can leave an unknown
outcome; inspect the daemon or Bridge session list before starting another.
The ledger does not contain the directory or provider arguments. A Bridge
control outage does not stop existing local sessions.

## Package layout

- `internal/bridgecontrol` — the WebSocket client, protocol types, revision bookkeeping, and connection-status reporting. Has no dependency on `cmd/bridgectl`.
- `internal/bridge` — `ControlObserver` (`control_observer.go`) is a small, PTY-content-free sibling of `TelemetryObserver`. `Supervisor` calls it on every lifecycle transition (start, writer-attach, detach, stop, terminal exit) via `WithControlObserver`.
- `internal/localserver` — the daemon composition root. Reads `config.Control` (an `endpoint` + `credential_file`, mirroring how telemetry's `collector_url`/`collector_credential_file` are wired) and, when both are present and the credential is well-formed, constructs the client and attaches it to the `Supervisor` before starting it.
- `cmd/bridgectl` — enrollment persistence (`bridge.go`) and `whoami`/`doctor` reporting.

## Enrollment compatibility

Bridge's device-token response gained `schema_version`, `control_endpoint`, and `control_credential` in PR #16. `schema_version < 2` (including its absence, decoding to `0`) means no control support: enrollment persists exactly as before PR #16, and `controlProvisioned(enrollment, secret)` (`cmd/bridgectl/bridge.go`) is the single source of truth used by `whoami`, `doctor`, and daemon wiring to decide whether control is usable.

An enrollment created before PR #16 stays a fully valid Bridge/telemetry enrollment. `doctor` reports `control - not provisioned — run bridgectl bridge login --force` rather than failing. Re-running `bridgectl login --force` against an upgraded Bridge is the documented migration path to pick up the new `bri_` credential; it also re-validates and re-persists organization/telemetry state, so it's safe to run even if telemetry was already configured.

The `bri_` control credential and `brc_` telemetry credential are validated with distinct regexes (`localserver.ControlCredentialPattern` / `CollectorCredentialPattern`) and are never accepted in place of one another, at both the enrollment-write path and the daemon-read path.

## Wire protocol (protocol v1, exact match to Bridge PR #16)

`internal/bridgecontrol/protocol.go` mirrors Bridge's `control/protocol.go` message-for-message: `hello`/`hello_ack`/`heartbeat`/`session_snapshot`/`session_started`/`session_updated`/`session_stopped`/`ack`/`error`, the same envelope shape, the same session status enum, and the same size limits (512 KiB messages, 500 sessions per snapshot, 128-byte message IDs, 64-byte `bridgectl_version`). `session_snapshot.sessions` is always sent as a concrete array (`[]`, never omitted or `null`) since Bridge requires an explicit empty array to report zero active sessions.

## Session revisions

Revisions are scoped to `session_id`, assigned lazily by the client **at send time** (`Client.sendEvent`/`sendSnapshot`), not at the moment a local state change occurs. This means a lifecycle notification dropped from bridgectl's bounded in-memory queue never creates a numeric gap on the wire — Bridge only ever sees a strictly increasing count of what was actually sent, which always satisfies its "current+1" contract.

`internal/bridgecontrol/revision.go`'s `RevisionStore` persists the last-assigned revision per session to `bridge-control-revisions.json` in the state directory. This matters only for a bridgectl **daemon restart** while a session is recovered (`SessionInfo.Recovered`): without it, a fresh in-memory counter would restart at revision 1, and Bridge's snapshot upsert (`revision >= current`) would silently ignore that row as stale, permanently failing to reconcile that session's true status.

## Initial snapshot and reconciliation

Immediately after `hello_ack`, the client sends an authoritative `session_snapshot` built from `Supervisor.List("")`, including live sessions and failed history (`bridgecontrol.ActiveSnapshots`). Stopped history is omitted. Including failed history prevents Bridge from inferring a daemon-orphaned session as stopped. The same snapshot is sent again after every reconnect and whenever Bridge sends an `error` with `code: "revision_gap"` or `reconcile_required: true`. No event replay is attempted — reconciliation is always "ask the Supervisor what's true right now," never "replay what I remember."

Per-session fields sent: `session_id`, `provider`, `project_id`, `status`, `revision`, `occurred_at`. Never PTY output, environment variables, credentials, or filesystem contents.

## Heartbeats

Sent every `heartbeat_interval_seconds` from `hello_ack` (30s from Bridge today). They establish connected/online/last-seen only — nothing about agent activity, waiting state, or progress. See "Interaction state (MAR-85)" below for that.

## Interaction state (MAR-85)

Runtime state (`status`: starting/running/attached/.../failed), interaction state, and control-plane connectivity are three separate axes and are never inferred from one another. `internal/bridge/interaction.go` defines the provider-neutral model: `bridge.Interaction{State, Revision, UpdatedAt, LastActivityAt, Pending, Evidence}`, with `State` one of `working`/`waiting_for_input`/`waiting_for_approval`/`idle`/`unknown`.

**Capability-gated, never guessed.** Interactive `claude` now reports through local structured hooks; `codex` and its `codex-app-server` alias report through the owning app-server relay. Both enable reporting by default, independent of this exporter. `transport: stdio` explicitly opts out. See [Session Status](docs/guides/session-status.md) for signals, limitations, and the public Go/gRPC API. Other providers remain unknown unless they have a structured observer. OpenCode server event mapping remains unimplemented (`TODO(#108)`).

**Stable pending-request identity.** `bridge.PendingRequest{ID, Type, Summary}` is never cleared by `Supervisor.WriteInput` — writing bytes to a session's stdin/PTY has no effect on `Interaction` at all. It is cleared only by a later `UpdateInteraction` call carrying authoritative evidence (a different pending request, a different state, or none). See `TestWriteInput_DoesNotClearPendingRequest` / `TestUpdateInteraction_AuthoritativeTransitionClearsPending` in `internal/bridge/interaction_test.go`.

**Revision semantics.** `Interaction.Revision` is a local, monotonic sequence bumped only on a real change (`Interaction.changed`: a different `State`, or a different `Pending` identity/summary) — a repeated report of the same value refreshes `LastActivityAt` only. On the wire, `internal/bridgecontrol` allocates its own independent, disk-persisted revision (`Client.interactions`, a second `RevisionStore` at `<RevisionPath>.interaction`) exactly mirroring the restart-durability reasoning above for session lifecycle revisions — so a daemon restart never reissues a low interaction revision Bridge would reject as stale. The wire field is only included when the local `Interaction.Revision` has actually changed since the last thing sent for that session (`Client.toInteractionPayload`), except in a `session_snapshot`, which always includes current interaction state (a full authoritative reconciliation, as required for a correct reconnect).

**Wire shape**, additive to `sessionPayload` (protocol v1, unversioned bump — an old Bridge ignores the unrecognized key, an old bridgectl simply never sends it):

```json
{
  "session_id": "...",
  "status": "running",
  "revision": 42,
  "interaction": {
    "state": "waiting_for_approval",
    "revision": 7,
    "updated_at": "...",
    "last_activity_at": "...",
    "pending_request": { "id": "req-1", "type": "approval", "summary": "Apply migration?" },
    "source": "codex-app-server",
    "capability": { "interaction_state_supported": true, "approval_state_supported": true, "pending_summary_supported": false }
  }
}
```

`pending_request.summary` is optional and provider-supplied only — never derived from raw terminal output, chain-of-thought, or transcript text. If a provider has no safe structured summary, `summary` stays empty and Bridge falls back to a generic label ("Waiting for your answer").

## Failure detection and reconnect

Two independent failure signals feed the same reconnect path:

1. An explicit read/write error (closed connection, reset, oversized/malformed message).
2. **Idle-read timeout**: every `conn.Read` is individually bounded to `3 × heartbeat_interval` (floor 30s). A silently dead connection — a network partition, a NAT/firewall black hole, a container taken off its network — does not reliably surface as a write error: a small write can be accepted into the local kernel socket buffer and report success even though nothing is actually being delivered. Bounding every read closes that gap and mirrors Bridge's own 90s server-side idle timeout for a 30s heartbeat interval. Verified against a real dev deployment: disconnecting the `control` service from its network is invisible at the TCP-write layer but is detected via this idle timeout within one bounded window.

Reconnection uses full-jitter bounded exponential backoff (`internal/bridgecontrol/backoff.go`): base 1s, cap 60s, floor 250ms, delay uniformly sampled from `[0, min(cap, base·2^attempt)]`. No unbounded retry loop, no busy loop, no unbounded memory (the event queue is a fixed-size 64-entry channel that drops the oldest pending notification under sustained backpressure rather than growing).

A `superseded` close (Bridge's generation-fencing evicting an older connection for the same installation once a newer `hello` succeeds) is treated as a normal disconnect-and-retry, not a special error path — confirmed against real Bridge behavior during testing (a stray second daemon process racing the same credential).

## Doctor / whoami

`doctor` reads a small `bridge-control-status.json` written by the client on every state transition (`connecting`/`connected`/`disconnected`/`auth_rejected`/`unavailable`), rather than opening its own probe connection: a second connection authenticated with the same installation credential would trigger Bridge's generation-fencing and evict the daemon's real, live connection. `whoami` never depends on a live network request; it reports `configured`/`not configured` from local enrollment state only.

## Deferred

Remote start, terminal access and supported Answer/Approve operations use the existing daemon session and supervisor APIs. The control protocol does not expose every bridgectl SDK operation. Provider capabilities continue to determine which structured interaction states and controls are available; see the "Interaction state (MAR-85)" section above.

## Enrollment activation and Codex resume

Login sends a same-user reload request through `enrollment-reload.json` in the
state directory after saving enrollment. The daemon applies only telemetry and
control settings and acknowledges the request ID in `enrollment-reload-result.json`.
Both files are private (0600) and contain no credentials. Startup ignores requests
left by an earlier daemon. Reload closes previous reporting clients before opening
replacements, preserves provider sessions, and publishes a fresh session snapshot.
Login waits up to 20 seconds for activation and the authenticated control connection;
a saved enrollment alone is not reported as a connected installation.

The Codex relay accepts separate picker and reconnect WebSockets. RPC request IDs
are scoped to each connection. A successful non-ephemeral `thread/start`,
`thread/resume`, or `thread/fork` response selects the owner connection. History
queries and disconnection of an auxiliary client cannot change the owner's pending
approval or response destination.
