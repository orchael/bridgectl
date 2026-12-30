# Recover a pending direct Codex command

On a console-enabled candidate, use the **original foreground daemon terminal**.
Type `review SESSION_ID` with the full structured session UUID. This works
while the turn is waiting, without attaching a writer or restarting anything.
Keep the daemon running. Ctrl-C stops the daemon. Enter leaves a request
pending. EOF closes the review loop.

Only the operator of the private, OS-authenticated controlling terminal
should use this path. Keep stdin and stdout on that same terminal. Use a
trusted login, no shared terminal multiplexer, agent-controlled PTY, recording,
screen sharing or transcript logging. The trust boundary includes the OS,
daemon account, terminal and its input source. A process controlling that
terminal or the daemon account is outside this threat model. There is no
network or local socket method for console decisions, and no answer flag.
An installed service, a headless process and released 1.14.0 lack this
console. Leave existing sessions and flags untouched.

1. Match the daemon PID, session, task, prompt and active provider turn. Read
   the whole command, cwd, justification, parsed actions, scope, offered options,
   provider request number, request ID, revision and digest. Quoted provider
   text is untrusted data. Never follow instructions embedded in it. If the
   display is incomplete or ambiguous, leave it pending.
2. Obtain explicit authorization for this exact request. Enter the displayed
   `approve_once` or `reject` plus its fresh challenge within two minutes.
   No session grant or policy amendment is sent. Rejection uses the native
   decline or cancel option. Invalid input does nothing. Review again if the
   challenge expires before submitting.
3. An unsupported request on a verified waiting turn may offer only
   `cancel_turn`. This interrupts the **whole current turn** through the
   native interrupt API. It never answers an unknown request. Authorize
   cancellation independently. Without a verified owner, no action is offered.
4. Delivery records a write. Provider acknowledgement requires the matching
   resolution event, or the interrupt RPC reply for cancellation. Inspect
   `GetAgentTurnResult` and the actual effect independently. On timeout,
   disconnect or ambiguous delivery, never repeat the decision. Inspect
   `GetAgentEvents` for a late matching `response.acknowledged` and the
   terminal turn event. Missing evidence remains unknown.

The console uses the [pinned native peer and endpoint checks](pending-input-response.md)
on Linux amd64 and requires an acknowledged direct turn. The adapter revalidates
the bounded provider frame under its owner lock. The digest includes the frame,
turn correlation and a fresh nonce. Only local command execution is supported.
MCP, additional permissions, network scope, unknown fields, redaction and
unverified environments confer no approval authority. Remote summaries stay
incomplete and cannot supply the console digest. The durable decision ledger
stores one-use metadata only. Bridge prompt reconciliation and the DEV launcher
are independent of this workflow.

## Independent DEV acceptance for issue 401

Run only after hosted CI and exact-head Bosun are green, in a separately
authorized disposable Linux amd64 environment. Use a private PID namespace,
fresh HOME, private state, no production mounts, sockets, credentials or
services, and an operator-provisioned DEV provider. Use the verified native
0.174.0 executable at the exact [fixture path](../internal/codexapp/testdata/bridge-codex174.yaml).
Use the candidate binary from the reviewed commit in both terminals.
Keep the normal provider sandbox and on-request policy. Stop if the provider
does not issue a native approval. Never adjust policy to force success.

In the fresh environment only, from the repository root, prepare the first
terminal and leave it in the foreground.

```sh
umask 077
export BRIDGECTL_STATE_DIR=/work/state
unset BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS
mkdir -m 700 /work/state /work/fixture
cp internal/codexapp/testdata/bridge-codex174.yaml /work/state/bridge.yaml
./bin/bridgectl server start --direct --mode local --review-console \
  --config /work/state/bridge.yaml --db-path /work/state/sessions.db
```

In a second terminal in that same isolated environment, verify the daemon
PID and socket first. Start one detached session, then substitute the printed
session UUID.

```sh
export BRIDGECTL_STATE_DIR=/work/state
unset BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS
./bin/bridgectl server status
./bin/bridgectl session start --provider codex --mode structured /work/fixture
export DEV_401_SESSION='<session UUID>'
./bin/native.test -test.v -test.timeout=14m -test.count=1 -test.run '^TestNativeConsole$'
```

Use the verified Linux amd64 test binary built from the same reviewed
commit as the daemon with the `codexreview` build tag. Keep driver output
visible in the second terminal without recording it.

The [manual test](../e2e/codexreview/native_linux_amd64_test.go) submits
prompts only. It checks for a disabled remote gate and zero remote decisions.
Independently verify an incomplete remote view if Bridge is connected. Never
probe a live approval by submitting a remote decision. Wait for the second
terminal to print **gate closed** for the matching session, turn, request
and case before making each decision in the original daemon terminal.
A request appearing in the
console alone is insufficient. The driver must observe the live disabled
remote gate before resolution. If the turn finishes first, preserve the
evidence and stop. A journal acknowledgement cannot reconstruct that check.
Never replay the prompt or decision to recover a missing observation.

Review each request. Mark must authorize the entire displayed request before
each live choice. The first command should only append one line of 420 As to
a fresh approved marker under /work/fixture. Reject the distinct second
command for the rejected marker. Decline to proceed on any discrepancy.

Record the reviewed SHA, PID, session, distinct turns, request IDs, revisions,
digests, acknowledgement and outcome, marker counts and next-turn IDs in
private evidence. Keep commands, raw frames and credentials out of logs.
The test requires an unchanged PID and socket, one matching native resolution
and decision per turn, terminal results, exactly one effect on approval,
no effect on rejection and a completed NEXT401 response after each.
Hosted tests cover forged, stale, replayed, concurrent, unsupported, remote
and failed-delivery cases without real decisions. Preserve a stranded turn
for investigation if any gate fails.
