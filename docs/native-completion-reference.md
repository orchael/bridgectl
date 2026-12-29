# MAR-388 native completion reference

Draft journal side of [Bridge #105](https://github.com/orchael/bridge/pull/105)
for [Bridge #96](https://github.com/orchael/bridge/pull/96). No daemon wiring,
transport change, capability advertisement, endpoint, credentials or activation.
The default store does not create the completion bucket. The tests supply
synthetic authority and receipts only.

## Contract boundary

A future trusted control adapter must verify capability negotiation, the live
connection generation, organization, installation, membership, session and
exact immutable conversation grant on every operation. Resolve the actor
independently of the grant subject. The binding is internal trusted state.
Never populate it from MCP input, session lifecycle messages or telemetry.
No such resolver exists on the current control connection. Do not advertise
support until both ends provide it and the signed proof reads are integrated.

* Open one preauthorized turn per store before completion. Require an existing
  Codex session and matching delivered or provider-acknowledged prompt. The
  grant lifetime is at most one hour. Another scope cannot replace a live slot.
  A reconnect requires the same binding and a strictly newer generation.
* Wait subscribes to a post-commit signal before reading durable state. The
  native event UUID, session and lossless decimal sequence are the complete
  notification. Derive source from the authenticated installation at Bridge.
  A duplicate append or missing receipt replays the same reference. Never
  discover work on a timer. Fence the final send on the same connection.
* Revalidate before returning proof. Preserve a separate bounded metadata
  projection from the exclusive start cursor through the current journal
  high-water mark, including sequence positions of unrelated turns. Read in
  pages of 16. This projection excludes text and request material. It must
  be paired with signed native result and journal checks by the receiver.
  A private UUID/digest index retains replay identity for each proof position
  until the proof is released. It contains no text or request data.
  Ordinary journal visibility and its 1,024-entry retention stay unchanged.
  A missing interval, conflicting terminal, upstream gap or overflow beyond
  2,048 entries fails closed. Reconcile explicitly. Never infer success.
* The authenticated handoff receipt requires durable Bridge pending storage.
  It ends reference replay only. Keep proof through downstream acceptance
  or expiry. Receipt checks bind the exact reference, phase, grant and
  generation. A revoked slot is inaccessible and cannot be resurrected.
  Expiry denies access immediately. Physical expiry cleanup occurs on the
  next append or authorized replacement. Acceptance deletes the proof and
  keeps its deduplication record for the remaining grant lifetime.
* Disconnect cancels the wait. Authoritative revocation must also tombstone
  the current stream. Recovery reattaches under current authority before
  reading or acknowledging anything. Local operation continues during a gap.

Hosted race and coverage fixtures use disposable Bolt stores. They do not
contact Bridge, a provider, an external callback or a live daemon. Passing
these tests does not demonstrate network push, chat wake or removal of the
existing Bridge producer timer.
