# Scoped execution provisioning (not enabled)

The scoped seal prototype is not registered with the daemon and is not a
production execution or receipt API. Desktops must keep lease reuse pending.
A process-group stop, an empty session projection, a successful kill request,
or an offline daemon is not a termination receipt.

Before a dedicated desktop runtime can be enabled, provisioning must supply:

* A cgroup v2 hierarchy delegated exclusively to a privileged control service,
  with writable cgroup creation and `cgroup.kill`, kernel support for atomic
  `clone3(CLONE_INTO_CGROUP)`, and a separate unprivileged execution identity.
  The execution identity must be unable to migrate itself or descendants,
  change the hierarchy or its ancestors, reach the control service or secrets,
  acquire elevated capabilities, or modify the ledger. A complete verifier for
  these properties and a protected launcher are not implemented.
* A private persistent local ledger directory and an externally anchored,
  monotonic anti-rollback identity. The experimental FileStore requires a
  directory owned by the daemon UID with mode 0700 and explicit initial
  provisioning. Its `scoped-seal.db` is not recreated during recovery. The
  adapter does **not** detect restoration of an older valid snapshot; it must
  not authorize a receipt until anti-rollback and loss detection are added.
* A durable enrolled daemon signing identity and a trusted registration mapping
  `key_id` to public key and exact installation. The prototype signs the JSON
  encoding of `version`, `key_id`, `binding`, `outcome`, and `boundary_id` in
  that order with Ed25519; `signature` is JSON base64. No key provisioning,
  receipt persistence or authenticated retrieval endpoint is implemented.
* An authenticated exact binding containing `organization_id`,
  `installation_id`, `lease_id`, `generation`, `workspace_id`, and
  `session_id`; independent trusted provisioning must reserve a unique boundary
  ID before preparation. A newer generation must have a distinct binding and
  boundary. A missing ledger, missing cgroup, reboot without verified continuity,
  unreachable host, or uncertain launch and stop remains pending.

Only after those guarantees are verified can the runtime connect the control
API to `scopedseal.Store` and `scopedseal.Boundary`. The local cgroup functions
currently provide atomic placement, kill, and event-reading primitives only;
none proves that a cgroup is protected or that its identity survived recovery.
