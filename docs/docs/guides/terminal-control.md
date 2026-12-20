---
title: Terminal Watch and Attach
---

Native PTY sessions, including Claude and Codex, can be watched without sending
input and attached when an operator needs to type. Watch is read only; an
attached writer can send keyboard bytes and resize the PTY. Only one writer can
own a session at a time. Structured interaction status is independent of these
terminal roles and does not change just because someone starts watching.

## CLI and browser clients

Use `bridgectl session watch <session-id>` to observe and
`bridgectl session attach <session-id>` to interact. Release the existing writer
before attaching from another client. The [web example](web-ui.md) demonstrates
xterm.js output rendering and observer/writer roles over the public gRPC API.
The example's Go HTTP server implements the browser transport; xterm.js runs
only in the browser.

## Outbound control transport

The optional outbound control adapter also supports terminal access. Its endpoint
and credential come from configuration/enrollment, with no hard-coded service
address in the terminal implementation. Updated daemons advertise
`terminal_session: true` in hello capabilities. Restart the daemon after updating
the binary so the capability is advertised.

A compatible authenticated gateway sends `terminal_request` and receives
`terminal_result` on the existing connection. Requests contain `request_id`,
`organization_id`, `installation_id`, `session_id`, a user/tab-scoped `client_id`,
`action`, `after_sequence` and `expires_at` (at most 30 seconds in the future).

| Action | Behavior |
| --- | --- |
| `watch` | Read retained output after the cursor; never claim a writer or resize. |
| `attach` | Acquire the existing single-writer slot, without forced takeover. |
| `input` | Write base64 `data` to the PTY; requires this client's writer lease. |
| `resize` | Set `cols` and `rows`; requires this client's writer lease. |
| `detach` | Release this client's writer lease; other writers are unaffected. |

Successful results contain a `window` with base64 `data`, `next_sequence`,
`gap`, `ended`, `writer`, `cols` and `rows`. Feed decoded bytes directly to the
terminal emulator, then advance the cursor. Serialize requests to preserve input
and output order. Do not automatically retry uncertain input. A `gap` means
retained output expired: reset the emulator, then write `data`. On a gap,
`data` is not a suffix of the stream but a self-contained checkpoint of the
current screen (soft reset; the main buffer and, when the app is in the
alternate screen, the alternate buffer entered the same way, so leaving it
later reveals the right main screen; every row with its colors and
attributes, character sets, saved cursor, scroll margins, keyboard/mouse/paste
modes, cursor position, visibility and pending wrap, the active colors and
link, and any escape sequence or UTF-8 character still incomplete at that
point), and `next_sequence` is the sequence that screen corresponds to.
Keep reading from `next_sequence`; later output continues in order. A viewer
that falls behind while the application is idle (for example Codex waiting at
an approval prompt) therefore shows the current screen immediately. `data` is
empty on a gap when no live screen exists (session history, sessions recovered
after a daemon restart, terminals larger than 500x300, a checkpoint over
64 KiB (both buffers count), or terminal state a checkpoint cannot reproduce
faithfully: custom tab stops, left/right margins, an unknown character set or
pending single shift, or an unterminated sequence that is over 4 KiB or has
already executed a control character);
display the available history in that case.
The window contains up to 64 KiB; input is limited to 16 KiB per request.
Resize accepts 2–500 columns and 1–300 rows. Stream-JSON providers do not have a
native PTY and are unavailable through this terminal path.

An optional `code` reports errors such as `writer_conflict`, `not_attached`,
`unsupported`, `invalid_request`, `busy`, `session_ended` or `unavailable`.
Treat failures as read-only until the operator explicitly attaches again.

An attached client sets `keep_writer: true` on watch refreshes to renew its lease;
ordinary watch requests release any lease held by that same client. Gateways
must authorize lease renewal with the same permission as attach/input.
Writer leases expire after 15 seconds without renewal and are released
when the control connection closes. At most 64 leases are held per connection.
Gateways must authorize every operation, bind client IDs to authenticated users
and tabs, prevent replay, and check current organization/installation membership.
Only explicit, authorized attach requests should enable browser input; watching
must never forward xterm-generated input or resize the remote PTY.

Terminal access intentionally sends real output, including any prompts, tool
output or other text visible in the session. The adapter keeps no extra transcript
store; output comes from the daemon's memory ring and configured BoltDB journal. Configure
gateway retention and access policies appropriately for its users. The structured
status feed remains separate and does not include this terminal output.

## Durable browser replay

New per-user installs, including first enrollment and `server init`, enable a
private database at `<state-dir>/supervision/sessions.db`. The state directory
defaults to `~/.config/bridgectl` and respects `BRIDGECTL_STATE_DIR`. Use a
private, persistent volume owned by the service account. The installed sample
config enables the same default. An existing YAML file without a persistence
setting stays off. Without YAML the CLI looks for an existing supervision
directory or evidence of an older installation (certs, daemon files, control
commands or a legacy sessions.db). Set the policy explicitly on images with
prepopulated state.

**This database contains sensitive plaintext.** PTY output can contain secrets,
source, terminal input echoed by applications and personal data. The store also
includes repository paths, session metadata, agent events and receipts. Prompt
and answer claims use digests, but the terminal may still display their contents.
Telemetry redaction does not sanitize the PTY journal. Use encrypted storage,
restrict backups and never attach this file to a bug report. New directories use
0700 and database files require 0600. Custom parents must already exist, be
writable by the owner and deny group and other writes. Avoid shared directories
and symlinks.

### Upgrade and rollback

Run under the daemon account, with the same environment and `--config` if the
service uses a custom file. First back up the YAML securely.

```sh
bridgectl server persistence
bridgectl server persistence --enable
```

The first command inspects next-start settings. The second atomically adds
`enabled: true` only when neither an explicit choice nor a path exists. Repeating
it preserves the file. Neither command restarts the daemon. A direct
`--db-path` overrides YAML, including `--db-path=` to disable. In YAML,
`enabled: false` wins over a path, an explicitly empty string disables storage,
and a nonempty path alone enables that database. Use an absolute path without
shell expansion.

```yaml
persistence:
  enabled: true
  retention_days: 30
  max_bytes: 536870912
  # db_path: /private/existing-directory/sessions.db
  # chunk_storage_bytes: 67108864
```

Drain sessions and reconcile pending deliveries before a planned manual
restart. Enabling storage cannot recover earlier unrecorded sessions. A restart
can interrupt processes and loses live PTYs, input and in-flight turns. A
surviving process can appear as recovered without live attach. After reconnect,
verify `agent_control_read_v1`, `agent_control_write_v1` and
`agent_control_interaction_v1` in Bridge. A policy restriction, stale connection,
old peer or unavailable interaction ledger can still prevent supervision.
Command discovery alone does not establish readiness.

To roll back, restore the previous YAML or set `enabled: false`, remove
conflicting service flags and schedule another manual restart. Preserve the
database and separate control receipts. Never restore stale claims over newer
ones or blindly resend uncertain requests. Older binaries may ignore new
settings or still honor a custom `db_path`. Disabling storage leaves existing
data on disk and disables durable remote writes.

### Limits and failure recovery

On open and on the first write after an hour, expired stopped or failed sessions
without a process are removed together with their replay data and indexes.
Active sessions and unresolved prompt, approval or answer receipts pin their
history. Unknown outcomes require reconciliation. The default is 30 days
(1 to 3650). bbolt reuses freed pages without shrinking the file or securely
erasing old bytes. Separate Bridge command receipts are outside this database
budget and are never deleted by this cleanup.

The default database budget is 512 MiB (64 MiB to 8 GiB). Admission reserves
32 MiB for transaction overhead and requires at least 32 MiB free on the
filesystem. A positive `chunk_storage_bytes` also caps encoded chunks per
session. Zero uses only the overall budget. Limits apply to new writes,
including upgrades with existing data. Unsafe storage prevents startup.
A full or failed journal blocks new durable actions and can leave gaps in live
output. A connected peer may still display earlier capabilities. Check ownership,
permissions, free space, volume quotas and database size. Free unrelated space
or increase the budget, then plan a clean restart. Do not delete the journal to
regain capacity.

Terminal watch reads and gRPC attach replay can page
through the saved prefix in 64 KiB windows. Each output frame carries its captured
columns and rows so browser emulators apply resizes in sequence.

`examples/web` uses this replay through its Go SSE server. Run `make web-build`,
then launch `./web --port 8080 --vite-port 0` from `examples/web`, with
`BRIDGECTL_STATE_DIR` pointing to the intended daemon. Set `WEB_HOST=127.0.0.1`
for a local-only example. Its writer waits for replay completion before sending
input or resize requests. Viewers preserve the recorded grid and can scroll
through xterm's 100,000-line browser buffer.

Full-screen applications using the alternate buffer need persisted screen
history in addition to ordinary terminal scrollback. Bridge's authenticated
session page provides that through redacted telemetry checkpoints and backward
pagination. Enable all telemetry event kinds and redacted text capture to populate
it. The example is a direct terminal client, not a replacement for Bridge's archive.
