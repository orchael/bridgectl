# DEV completion link

This is an inactive adapter above the journal in #399. No CLI or daemon
advertises it. Use only on a confidential authenticated control substream.
The transport owner must negotiate native-completion/v1 on both ends, derive
a fresh connection-bound 32-byte key for this stream, fence every write,
and cancel on disconnect or revocation. Never reuse a token or persist the key.
The independent current-authority check must bind organization, installation,
actor, subject, epoch, session, turn, task, prompt, run, cursor, expiry and
generation before any frame. A valid frame cannot grant authority.

Frames use a four-byte big-endian length bounded to 256 KiB, HMAC-SHA256
and canonical Go JSON. The MAC binds direction, locally resolved scope,
generation, monotonically alternating frame index and payload. Start a new
generation and key after every failure. Never retry inside a damaged stream.

Bridge opens with an empty reference or its one durable record. The owner
waits for a committed reference or matches the retained one. Result and proof
requests carry that exact reference. A pending receipt follows durable staging.
An accepted receipt follows durable downstream acceptance. Recovery of a
lost final receipt can repeat acceptance without publishing again. Missing
proof, conflicting scope or a stale generation must stop the transfer.
A disconnected reader must be canceled by its transport even while waiting
for the first commit. Authoritative revocation must tombstone the store.

No automatic registration, live transport, production endpoint, provider
decision or conversation wake is supplied by this adapter.
