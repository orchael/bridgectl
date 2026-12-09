# Receipt-key adoption service: disabled integration

The DEVICE-31 loader in `internal/receiptadoption` follows desktopctl feature
commit `a2d0c807c014499ae8dad895739a3d5da88e18da`:
`/var/lib/desktopctl/execution-git/receipt-keys/<operationId>.json` contains a
camelCase `binding` and base64 Ed25519 `seed`. The loader requires root in
production, opens the directory without symlink traversal, requires directory
mode 0700 and a single-link root-owned mode 0600 regular file, and compares the
stored operation, tenant, jobs, lease generation, instance, image, device,
organization and installation with the expected binding. It also derives and
checks the public key and key ID. The in-process signer exposes adoption-domain
signatures only and does not export the seed. Loading the key does not prove
that the current desktop lease is authorized or that process containment works.

This loader and the durable journal are not wired to a service or daemon. Do not
deploy or call them as an authority. An exact signed-authorization lookup is
available for a committed journal operation; it does not sign, create a record,
or treat a missing record as an abort. Journal deletion and restoration of an
older snapshot cannot currently be detected.

A production service requires a separately provisioned root-owned private
journal and socket, a dedicated daemon OS identity unavailable to workload
processes, kernel peer-credential checks on each connection, and a protocol
that binds every operation to that peer and the independently signed Desktops
authorization. Desktops must provide a current lease-generation reservation
and a crash-safe, externally anchored rollback and revocation fence spanning
the journal commit. An ordinary online status query or a local counter is not
sufficient. Service startup must fail closed if these cannot be established; no
fallback may generate a new journal or key. Independent authenticated lookup
must return pending when authority or durable state is uncertain.

The signed authorization and evidence proposal is maintained in the Bridge
feature branch at `docs/desktop-receipt-adoption-proposal.md`. Its decision and
key possession signatures do not enable key registration, dispatch, or a claim
that the process tree terminated. Those require the separate generation fence
and protected cgroup proof. No existing daemon or service is changed by this
prototype.

## FENCE-21 local transport and Desktops requirements

`ServeLocal` is a root-only Unix listener handler. Startup requires a dedicated
non-root daemon UID and a socket below root-owned directories that are not
group- or world-writable. Both `ServeLocal` and `CallLocal` use `SO_PEERCRED`;
the service checks the daemon UID and the client checks that the server is root.
The daemon UID must not be available to workloads. Local request JSON has
`action` (`decide` or `lookup`), `authorization`, and
`authorization_signature`; responses are `pending` or `committed` with evidence.
The current production service has no backend and always returns `pending`.
It is not started by any daemon, has no readiness advertisement, and does not
load keys or expose old journal evidence. The service and client APIs are
independently testable, but not integrated into the running daemon.

Desktops must provide durable reserve/authorize/commit and same-operation
lookup, authenticated with a least-privilege service principal, for the exact
operation ID and canonical binding digest. The binding must include tenant,
provision and bind jobs, lease ID and generation, organization, installation,
instance, image, device, key ID and public key. Changed replays must conflict.
Commit must serialize with lease revocation, and a lost response must reconcile
by operation ID and digest without a second effect. The service needs an
externally anchored generation and durable decision so an old local journal
snapshot cannot produce or return evidence after lease loss. Desktops must
provide a fresh authenticated current-lease result at each use; a previously
issued signature is historical and cannot be revoked retroactively. If the
fence, status, or commit outcome is uncertain, both decide and lookup remain
pending. Expiry and renewal must not silently change operation identity.

Desktops PR #71 at `fec14576485f14eaeb0be1b0d732bf4047e17fdf`
publishes `POST /api/machine/v1/bridge-key-adoptions` with `reserve`
(`binding`, `workspace_id`), `authorize` and `release` (`operation_id`,
`binding_digest`), and `commit` (those fields plus `evidence`). Reconciliation
uses `GET /api/machine/v1/bridge-key-adoptions?operationId=<uuid>` with the
`X-Bridge-Adoption-Binding-Digest` header. Reserve computes lowercase SHA-256 of
`desktops-bridge-adoption-reservation-v1\n` plus compact Go JSON of the
ordered `{"binding":...,"workspace_id":...}` object. Its signed authorization
and evidence bytes match the v1 proposal and use `ed25519-sha256:` key IDs.
Authentication uses the dedicated `desktops:bridge-key-reserve` principal and
`ORCHAEL_BRIDGE_KEY_ADOPTION_SIGNER_FILE` signer. `evidence_recorded` records
proof, not activation; release after authorization may require reconciliation.

The signed authorization itself does not include workspace ID or the
reservation digest, and no implemented atomic current-lease fence spans
local journal decision and subsequent evidence use. Authenticated response
transport and the reserved digest therefore cannot substitute for binding
workspace in independently verifiable evidence, or for an external rollback
and revocation fence. Adoption-47 responses and their durable lookup need to
be integrated and tested with those guarantees before a production backend
can be enabled. The separate legacy key-reservation endpoint still expects
UUID key IDs. Process containment and termination proof remain independent.

## HOST-23 effect staging

`EffectStore` records independently signed Desktops v2 effect intents in an
explicitly provisioned durable journal. It serializes intent writes and rejects
changed operation bindings, stale generations, conflicting effect IDs and a
late activation after a staged revocation. Reopening the journal permits exact
intent replay. `Stage` always returns pending: persistence is not effect
consumption, and a restored older valid journal cannot be detected locally.
Nothing in the daemon or local service registers this store as a backend.

The v2 fence and host-receipt verifiers check the wire domains, exact binding,
effect IDs, key separation and signatures. Receipt verification does not prove
that its checkpoint is truthful; this code never signs an independent host
receipt. The signer must be a separately protected verifier whose checkpoint is
externally anchored against rollback and whose result is atomic with the
current Desktops lease and effect. A signed historical fence is insufficient.

The scoped cgroup launcher remains an unregistered primitive. Its real
protected hierarchy and process-tree termination cannot be validated on this
host because `/sys/fs/cgroup` is read-only. Do not use an accepted stop,
missing session, restart, or offline state as termination evidence. Execution
and readiness remain disabled until the host fence, rollback anchor and real
protected containment are verified together.

## Disposable delegated-cgroup fixture (FENCE-24)

Run `BRIDGECTL_TEST_CGROUP_ROOT=/path/to/disposable/delegated/cgroup go test
-race -count=1 -run '^TestDelegatedCgroupIntegration$' ./internal/scopedseal`
only on a test host with a writable cgroup v2 subtree delegated to the test
identity, permission to create and remove child cgroups and write `cgroup.kill`,
a kernel and sandbox permitting `clone3(CLONE_INTO_CGROUP)`, and `setsid`
available. The test creates a uniquely named child, starts only its own shell
and descendant inside that child, kills that child cgroup, and waits for
`populated 0`. It does not test UID isolation, escape prevention against
privileged descendants, reboot recovery, or an authoritative receipt.

Without the environment variable the test skips. On this development host the
cgroup mount is read-only; do not remount it or change developer daemons. A
separate disposable test host is needed for the real fixture and for a later
protected hierarchy and termination-proof acceptance test.

## FENCE-25 local input checkpoint

The disabled `scopedseal.Protocol.Input` prototype serializes an input callback
with launch and seal under the same binding lock. It accepts input only after a
successful launch has been durably marked running, and rejects it after the
seal tombstone. An interrupted or uncertain launch remains pending; a callback
error can still mean input was delivered and must not trigger a blind retry.
The scoped-seal store is not rollback protected, and this local lock is not a
current-lease check. The caller would have to hold the authoritative Desktops
fence through the effect before any production wiring. No independent
protected termination signer or process-tree proof is enabled by this change.

The cross-service consume/lookup proposal is in Bridge PR #72 at
`docs/desktop-receipt-adoption-proposal.md` under FENCE-24. Until its authority
and host rollback anchor are implemented and reconciled, the local service
continues to return pending and runtime readiness remains disabled.

## CONSUME-26 checkpoint

Desktops PR #71 commit `03c78b92ecfa62514a7cc983238e4317128ac984`
publishes `/api/machine/v2/bridge-key-adoptions/consume`. The isolated
`ConsumeClient` uses the distinct `desktops:bridge-adoption-host` token and
an independent pinned Ed25519 host signer. POST signs the ordered operation,
binding digest, effect, action, host incarnation and previous/next checkpoint
fields with `desktops-bridge-adoption-consume-v2\n`. After an uncertain reply,
GET uses the original operation and effect IDs and binding-digest header; the
client compares every returned field and the full request digest. A `202`,
unavailable endpoint or mismatched response remains pending. A `200`
`checkpoint_recorded` observation is historical, including after cancellation,
and does not authorize a local effect or establish current lease validity.

The client is not connected to the local service or runtime. A protected
monotonic host incarnation and checkpoint, atomic local effect gate, v2
termination signer and independently verifiable cgroup boundary are still
required. Missing authority or any uncertainty must keep readiness closed.

The user reported that `TestDelegatedCgroupIntegration` passed at bridgectl
commit `50f75b9e554e1da9875f2c399d5c6be849a1291e` on a separate host. This is
external evidence for the low-level fixture only; it was not rerun on this
read-only-cgroup host and does not prove the protected runtime or receipt.

## GATE-27 consume binding checkpoint

`PrepareConsume` validates the pinned Desktops v2 fence against the exact
workspace, lease generation and installation, then maps its operation, action
and effect ID into the consume-v2 request with the v2 binding digest and the
supplied host incarnation and previous/next checkpoints. It performs no network
request and does not authorize a local effect. A current lease, protected
monotonic checkpoint and atomic local gate remain mandatory; historical
checkpoint lookup is not proof of any of them. The local service and readiness
remain disabled.

On this development host, an explicit disposable fixture attempt failed while
creating its unique child directory under `/sys/fs/cgroup` with `permission
denied`; the cgroup mount is read-only. No existing cgroup was modified. The
separately reported fixture success at `50f75b9` remains low-level evidence and
does not prove protected containment, host rollback resistance or a trusted
termination signer.

## PROVIDER-28 adapter checkpoint

`internal/runprovider` supplies a Linux-only HTTP handler and the blocking
`adapter(ctx, unixSocket)` callback shape documented by desktopctl PR #405
at `d6d3f8f5ac4572a308565dd4404a1226f9e8466b`. The handler forwards only
`POST /v1/responses`, bounds request and response bodies, strips caller headers,
and checks the Unix server's root UID via `SO_PEERCRED`. Callback cancellation
cancels in-flight relay requests. The desktopctl relay separately authenticates
the connecting dedicated run UID. No provider secret enters this component.

This is not yet a production launcher. The callback requires an `OwnedWork`
implementation that creates an exclusive per-run network namespace and run
identity, serves HTTP only inside that namespace, and stops and reaps the
work process and listener before returning. That implementation and an
authoritative session-long lease fence are not present or registered. The
existing shared-loopback Codex provider cannot supply that isolation. The
protected cgroup termination receipt and trusted gate are also still missing;
therefore no capability or runtime readiness is enabled by this package.

## LAUNCH-31 socket validation checkpoint

`NewOwnedRelay` validates the desktopctl socket contract for an explicitly
supplied non-root run UID: a `0600` socket owned by that UID inside a
root-owned `0711` directory. It resolves the directory without symlinks,
pins its file descriptor across path renames, checks the Unix peer UID on
each connection, and fails closed if those checks are unavailable. This is
an unregistered relay building block, not a launcher or held lease fence.
The dedicated identity and network namespace, protected cgroup, current
lease authority spanning preflight through cleanup, rollback anchor, and
independent termination proof are still required before execution readiness.

## BOUNDARY-32 cgroup lifecycle checkpoint

The unregistered cgroup primitive can kill a disposable subtree and poll for a
fresh `populated 0`, rejecting canceled, unreadable and disconnected state.
This observation is not a termination receipt: secure cgroup ownership and
migration prevention, binding to a boot incarnation, an externally anchored
ledger and a trusted signer still need to be established together. The
in-memory test boundary models these guarantees; it does not supply them. No
production boundary is registered and execution readiness remains disabled.

## AUTHORITY-33 host-effect reconciliation

Desktops commit `d62667f` adds `POST` and `GET`
`/api/machine/v2/bridge-key-adoptions/effects` for `start` and `input`.
The client signs the exact ordered effect, host incarnation, activation
checkpoint, session and payload digest with the host key. It checks every
returned lease generation, workspace, installation, session and payload field.
`HostEffectStore` records the immutable request before POST and recovers the
original fields for GET after an uncertain reply; changed replay is rejected.
The store is not rollback protected and is not registered by the daemon.
The server's `reserved` result is a durable reservation, not a held lease:
its transaction ends before a host effect. No start, input, seal receipt or
runtime readiness is authorized by this client or journal. A protected
monotonic gate, lease hold spanning the effect, and trusted termination proof
remain mandatory.

## HOLD-34 required authority and host protocol

The Desktops `effects` POST at `d62667f` records an effect while holding its
lease transaction; it releases that lock before the response and is not a
session-long hold. GET returns reconciliation state, not permission to execute.
The daemon control `Command` now carries an `ExecutionInput` lease and effect
binding, but no production authority backend validates and holds that binding.
No production scoped start/stop backend is registered. These gaps prevent a
safe runtime integration using the existing API alone.

For Desktops to coordinate implementation, the minimum missing operation is an
independently authenticated **acquire/renew/release/lookup execution hold** for
one tenant, lease ID and generation, workspace, Bridge organization and
installation, session, host incarnation, and immutable hold operation ID.
Acquire must atomically check the current lease and existing effect binding,
serialize with revocation, expiration, generation advancement and workspace
reuse, and durably create a hold. Repeating an identical operation must return
its original identity; changed bindings conflict. The hold must remain a reuse
block through network loss, expiry, revocation and host uncertainty. Release or
revocation must not permit reuse until an independent, exact-binding termination
receipt has been verified. Lookup must distinguish held, revoking and released
states after lost replies; an unknown or inaccessible result remains pending.
A signed expiry alone is insufficient to prove the remote lease is still held.

The host also needs a privileged gate with state anchored outside snapshots:
a monotonic host incarnation and checkpoint bound to that hold, plus an atomic
per-binding gate covering effect identity, launch/input, and durable sealing.
The gate must stop admitting effects on lease loss and keep the isolated process
contained until trusted tree-exit proof is produced. Recovery must compare its
protected checkpoint to the authority before admitting effects; missing,
rolled-back, conflicting or unverifiable state stays pending. The protected
signer must independently verify the exact boundary and binding before issuing
never-started or termination evidence. A separate root-protected hierarchy,
process identity and key provisioning contract is required; the development
host's read-only cgroup mount is not that resource.

Input dispatch additionally needs the original effect ID, lease ID and
generation, workspace and exact session binding delivered through the control
protocol and checked against the same held gate before any input side effect.
Until these operations and host resources are implemented and validated
together, `ScopedStartFunc` and `ScopedStopFunc` must not be configured in
production, and execution capability and termination receipts remain disabled.

## INPUT-35 scoped instruction envelope

The daemon control `instruct` command may carry an `execution` object with
`tenant_id`, `lease` (`lease_id`, `generation`, `workspace_id`),
`operation_id`, `effect_id`, `attempt_id`, `host_incarnation`,
`binding_digest`, `checkpoint_sha256`, and `payload_sha256`. Organization,
installation, session and `command_id` remain top-level fields.
`payload_sha256` is lowercase SHA-256 over the UTF-8 instruction text. This
wire shape requires Bridge agreement before enabling the producer. Session
binding is durably reserved before a scoped start, and scoped input requires
an exact match; unbound input cannot use the ordinary instruction callback for
a recorded scoped session. A changed command or reused effect ID conflicts;
an uncertain callback outcome is recorded as unknown and is not redispatched.

The Desktops hold contract at PR #71 head
`1181de7e40696b862d484d7888a8d67af63f76b3` uses the same operation, effect,
attempt, host incarnation, checkpoint, session and payload identity. Its
signed begin/lookup/finish endpoint does not itself implement the protected
host gate. No production `ScopedInstructionFunc` is registered: a caller must
hold independently verified current authority across the effect and compare
all tenant and installation identities. The local journal is not rollback
protected. Missing authority returns `execution_authority_unavailable`; neither
this envelope nor a hold reservation enables execution or proves termination.
