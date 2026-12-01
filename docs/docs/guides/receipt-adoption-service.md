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
