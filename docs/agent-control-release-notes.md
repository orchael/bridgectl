# Agent control release notes (planned v1.12.1)

The next patch release introduces the provider-neutral agent-control protocol
for Bridge #93 and bridgectl #361. Automation created a v1.12.0 source tag,
but publication was canceled after a review found a response-deadline race.
That tag did not have a GitHub release or apt package and is retracted in the
module. The release automation selects the final version from the latest tag;
verify that it selects v1.12.1 before publishing these notes.

## Highlights

- Ordinary subscription-authenticated Claude Code sessions support remote
  prompts, follow-ups, typed questions, exact Bash approve-once and rejection,
  interruption, structured results and bounded event replay. Claude Code
  2.1.295 or newer is required for remote prompt control because its blocking
  `UserPromptSubmit` hook prevents an unverified prompt from running if the
  verifier crashes, times out or is unavailable. An observed `SessionStart`
  hook and the exact session hook configuration are required at runtime. The
  version probe invokes the configured Claude launcher, including a Node
  script when present, and accepts only Claude Code version output. The normal
  execution-mode wrapper forwards the exact prompt guard; if the selected
  adapter cannot provide that required guard, remote prompt control is
  disabled while local interactive use remains available.
  Older or unrecognized versions retain normal local interactive use.
- Codex interactive relay and direct app-server sessions expose the same
  provider-neutral operations where supported. The direct app-server provides
  native prompt and decision acknowledgements; interactive observations carry
  their evidence source instead of claiming native acknowledgement. Both
  Codex modes keep their app-server transport in a private Unix socket
  directory instead of an unauthenticated loopback listener. This protects
  against other OS users; processes under the same bridgectl service UID
  remain in one host trust domain. Use separate OS users or hosts for
  mutually untrusted tenants. Windows agent sessions remain unsupported
  because the existing PTY layer lacks ConPTY support; Windows client-only
  commands retain their prior support.
- The optional Claude Agent SDK adapter remains available as a structured
  alternative. It requires Node.js 24+, the pinned SDK package, and separately
  billed Anthropic, Bedrock or Vertex credentials. Ordinary Claude supervision
  needs none of these extra requirements. SDK Bash approval callbacks are
  denied and the approval capability is disabled: Claude settings can override
  the child working-directory setting, so the effective directory cannot be
  bound to an exact remote decision. SDK child processes do not receive the
  adapter's private control credentials.
- A durable, bounded event journal and prompt and response ledgers support
  cursor replay, gap reporting, idempotency and explicit unknown delivery.
  Approval decisions bind to the exact request ID, revision and digest, and
  never grant persistent wildcard permissions.

## Configuration and compatibility

Interactive mode remains the default for `bridgectl` and `bridgectl session
start --provider claude|codex <repo>`. Existing permission presets, provider
authentication, local attachment, user and repository configuration, and
telemetry remain in place. `--mode structured` is optional for direct Codex
app-server or Claude Agent SDK operation. Set
`BRIDGECTL_CLAUDE_REMOTE_APPROVAL=0` in the server environment to disable
Claude's remote Bash approvals and question answers. Codex 0.175.0 requires
`--enable default_mode_request_user_input` in provider args for proactive
default-mode questions. Existing Bridge versions can continue to use the old
session API; Bridge #93 must negotiate `protocol_version=1.0` and individual
capabilities before exposing the new MCP controls.

The exact gRPC operations, status and error codes, event evidence semantics,
contract fixtures and recovery rules are in
[`agent-control-protocol-v1.md`](agent-control-protocol-v1.md). The per-mode
capability matrix and real-provider evidence are in
[`agent-control-capabilities.md`](agent-control-capabilities.md).

## Upgrade and rollback

Install the published package or archive using the existing host installation
method. Keep the prior package or binary for rollback and preserve the host's
config, enrollment and state directory. Upgrade the daemon only after checking
for active sessions: provider processes and hook listeners cannot be reattached
across a bridgectl daemon restart, so schedule a drain or a human-approved stop
for any sessions that must survive the change. The production canary must be
limited to do-dev2 before a wider rollout. Roll back by reinstalling the prior
version through the same package manager or restoring the saved prior binary,
then restarting the same service with its original configuration and state.
Do not delete the state directory. A rollback cannot reattach a provider
process that was stopped during the upgrade.

## Known limits

Bridge #93 must implement MCP tools, delegated authorization, controller
leases and persistent supervision; bridgectl does not provide those services.
Bridgectl restart preserves the bounded ledgers and journal but cannot
reattach to a live PTY, SDK callback or app-server process. A Bridge network
disconnect while bridgectl remains running can recover via cursor replay.
Unknown prompt or decision delivery requires reconciliation or human takeover;
never retry it blindly. Claude interactive approval is limited to exact Bash
requests supplied by its hook. The Claude SDK adapter does not offer remote
approval; real SDK interruption remains unverified. Turn completion does
not imply completion of Bridge's external task.
