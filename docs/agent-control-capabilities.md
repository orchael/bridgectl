# Agent control capability matrix (#361)

Checked against bridgectl's adapters on 2026-12-13. Upstream support alone does
not make a capability available to Bridge. Every session reports its own
`GetAgentCapabilities` flags; Bridge must use those flags and the exact pending
request's `available_decisions` before presenting an operation.

| Execution mode | Prompt and messages | Questions | Exact approval | Turn interrupt | Durable replay | Restart resume |
| --- | --- | --- | --- | --- | --- | --- |
| Claude Code interactive PTY + hooks | Remote bracketed-paste prompts require v2.1.295+, an installed `onFailure=block` hook and an observed SessionStart; final assistant message from `Stop` | One `AskUserQuestion` via exact hook callback (choice, multi-choice, free text) | Bash `PermissionRequest` only; exact command/cwd digest, approve once or reject | Remote Ctrl+C requires remote prompt capability; v2.1.335+ `Interrupt` hook confirms cancellation, while older supported versions use terminal reconciliation | 1024-event bridgectl journal when durable store is active | No: PTY and hook listener cannot be reattached after bridgectl restart |
| Claude Agent SDK structured | Streaming, multi-turn, assistant text and result | One `AskUserQuestion` callback at a time; choice, multi-choice, free text | Unsupported: Bash callback requests are denied because effective cwd cannot be proven when settings override the child environment | SDK `interrupt()` for active turn | 1024-event bridgectl journal while process lives | No: SDK process and callback cannot be reattached after bridgectl restart |
| Codex interactive TUI relay | Bounded app-server activity, follow-up prompt while idle | One non-secret `requestUserInput` question when `default_mode_request_user_input` is explicitly enabled or observed | Supported command approvals only | Exact active turn | Conditional 1024-event journal when durable storage and event sink are active; relay process owns live responses | No |
| Codex direct structured app-server | Provider item/turn events, follow-up prompt while idle | One non-secret `requestUserInput` question when `default_mode_request_user_input` is explicitly enabled or a question has been observed | Complete provider command request with cwd, scope, reason, digest and supported decisions | Exact active turn | 1024-event bridgectl journal while process lives | No: owning app-server process is tied to bridgectl session |
| OpenCode | Existing observation | No adapter | No adapter | No remote control adapter | No | No |

The supported interactive Claude adapter and both structured adapters support a first-class prompt ledger, typed pending
request API, and separate stop-session API. Only adapters that advertise exact approval expose remote approval decisions.
The Codex direct adapter receives an authoritative `turn/start` RPC result;
structured Codex launch flags for model, sandbox and approval policy are
translated to app-server configuration. Unsupported or unsafe TUI-only flags
fail session startup rather than being silently dropped.
Both Codex modes use app-server Unix sockets inside a session-owned 0700
directory. The interactive relay's socket has the same protection; no
unauthenticated loopback listener is exposed by these production paths.
The directory protects against other OS users, not processes sharing the
bridgectl service UID. Keep mutually untrusted tenants on separate OS users
or hosts. Agent sessions on Windows remain unsupported by the existing PTY
layer; Windows client-only commands are unaffected.
Structured Claude translates supported CLI restrictions (`--permission-mode`,
`--disallowedTools`, `--tools`, `--settings`, `--setting-sources`, and `--model`)
to SDK options. Unsupported launch flags fail startup. A configured permission
preset cannot be weakened by a conflicting mode flag. Provider health checks
evaluate the selected execution mode; credentials are checked for a configured
API-billed mechanism, while actual account/model access is established by a
live provider call.
The Claude SDK adapter only acknowledges a prompt after model output or a tool
callback proves the SDK consumed it. An HTTP response from its local adapter
only means delivered. Claude's callback resolution does not prove that a tool
was executed, so no provider acknowledgement is reported for that response.
The SDK child environment excludes sidecar-only `BRIDGECTL_CLAUDE_SDK_*`
control credentials. Bridgectl requests Claude's
`CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=1` setting, but Claude settings can
override this value. The SDK therefore denies Bash callback requests and
advertises `structured_approval_supported=false` until effective working
directory evidence is available. Ordinary interactive Claude exact approvals
remain supported through hooks.

`control_level` is `partial` for both structured modes because callback scope,
restart recovery and some provider operations are limited. Unsupported
operations fail closed. No adapter emits hidden model reasoning. A command
approval is never inferred from executable name.

The ordinary Claude Code session is also `partial`. Bridgectl uses its existing
bounded VT emulator to recognize the composer, while Claude's
`UserPromptSubmit`, `PermissionRequest`, `Stop`, and (on v2.1.335+) `Interrupt`
hooks supply separate signals. An armed blocking `UserPromptSubmit` hook
compares the exact submitted text against a keyed digest before model
execution. A match emits `prompt.verified` with `source=provider-hook` and
`verification=observed_transition`; this is not native provider
acknowledgement because another hook can still block the prompt. A mismatch
is blocked and recorded as `delivery_unknown`. Claude v2.1.295+ also uses
`onFailure=block` so verifier crashes and timeouts cannot execute a remote
prompt. Bridgectl requires that version, the blocking hook in the final merged
settings, and an observed SessionStart hook before it advertises or accepts
remote PTY prompts or turn interruption. It rechecks the hook settings for
each remote terminal action. Earlier or unknown versions can fail open on hook
timeout; they retain ordinary local use and supported hook-based responses but
have remote prompt and turn capabilities disabled. The prompt is recorded as `delivered` after
the PTY write. `Stop` supplies a final-message candidate; a fresh, stable
idle composer confirms observational turn completion.

Exact Bash decisions and one-question answers are delivered by a
session-local hook, with no persistent permission grant. The local Claude
dialog remains available and can win the race. Unsupported menus, multiple
simultaneous questions, ambiguous terminal states, and missing hook signals
fail closed. A local writer owns the PTY and blocks new remote prompts;
subsequent local input invalidates remote turn correlation. Terminal Ctrl+C
delivery is not provider acceptance. On supported versions, the `Interrupt`
hook confirms that the turn ended. On older versions, a stable empty composer
or the exact hook-verified remote prompt restored in the composer can confirm
an observed interruption after Ctrl+C if no Stop candidate arrived. Claude
can restore the interrupted remote prompt into its composer; bridgectl clears
it only when its digest exactly matches the cancelled remote submission and
verifies the composer is empty.
A modified draft requires human takeover.

Claude Code 2.1.126 and 2.1.341 can render ghost suggestions or collapsed
pastes that make the VT composer differ from the submitted text. For a long
paste, the composer displayed `[Pasted text #1 +24 lines]` while the hook
received expanded content framed by matching `pasted_content` ID tags. The
adapter removes only that provider-added outer frame and requires the inner
bytes to match the submitted prompt exactly. The adapter
waits for a stable recognized composer, then lets the blocking
`UserPromptSubmit` hook validate the exact content before model execution.
It records the visual digest separately from hook verification. The native
`prompt_id` in newer Claude hooks is distinct from bridgectl's remote prompt
ID; the adapter tracks both to reject stale Stop and Interrupt hooks.

## Launch

Use a running bridgectl server and the normal provider name. Interactive mode
remains the default and supports the translated operations above. Structured
mode is an optional alternative, separate from the existing permission preset:

```sh
bridgectl session start --provider claude /path/to/repo
bridgectl session start --provider codex /path/to/repo
bridgectl session start --provider codex --mode structured /path/to/repo
bridgectl session start --provider claude --mode structured /path/to/repo
```

For ordinary Claude sessions, the session-local permission hook is enabled by
default. Set `BRIDGECTL_CLAUDE_REMOTE_APPROVAL=0` in the bridgectl server
environment to disable remote Bash approvals and remote question answers. The
normal Claude Code subscription login remains valid; Node.js, the Claude Agent
SDK, and an API-billed credential are required only for optional structured
mode. The hook never writes `updatedPermissions` or changes the permission
preset. The existing local permission dialog remains active.

The repository pins Codex 0.175.0. This version exposes `request_user_input`
in default mode only when the
under-development feature is explicitly enabled. Add
`"--enable", "default_mode_request_user_input"` to the Codex provider's
`args` in the execution host's server configuration (after any Node launcher
script), then use the same structured CLI command above. Without that flag,
structured question capability is false until the provider actually raises
a supported question. This opt-in does not change the sandbox or approval
preset.

`agent.mode: structured` in user or repository `.bridgectl.yaml` selects the
same mode. The interactive commands retain their existing behavior. Claude
structured mode requires Node.js 24+, the pinned
`@anthropic-ai/claude-agent-sdk@0.3.337` installed beside bridgectl or at
`BRIDGECTL_CLAUDE_SDK_MODULE_ROOT` (the Docker image uses `/app`), and API-billed Anthropic, Bedrock or
Vertex authentication. Claude Code subscription OAuth is not accepted by this
adapter. Use `pnpm install --frozen-lockfile` in this repository to install
the pinned SDK. The adapter starts a managed loopback process and uses a random
per-session bearer token; it is stopped with the session.
On Bedrock, set `BRIDGECTL_CLAUDE_SDK_MODEL` to an enabled inference profile
for the account and region; a model visible in the Bedrock catalog may still
be unavailable to the account. The session's `model` option overrides it.

## Provider evidence and limitations

- Real Codex CLI 0.175.0 relay test passed prompt, interrupt, follow-up and
  bounded result. The direct app-server test observed a real request for a
  read-only `python3 -c 'print("BLUE")'` command requiring escalation, captured
  its exact command/cwd, and separately verified approve-once and rejection
  on the pinned 0.175.0 CLI.
  The provider acknowledged both decisions; the approved command and turn
  completed. This reproduces the approval class in #361; the issue body did
  not include the exact original command. The initial real direct-session
  question probe used Codex's default mode, where this installation did not
  expose `request_user_input`. A second real Codex CLI 0.175.0 test launched
  with `--enable default_mode_request_user_input`; it received a typed
  single-choice question, delivered the chosen answer, received provider
  acknowledgement, and completed the turn. Real direct-session disconnect
  and restart remain unverified.
- The Claude SDK adapter has deterministic mocked streaming tests. A real
  Bedrock session completed two prompts with structured output and results.
  A separate real run reached an `AskUserQuestion` callback, delivered a
  typed answer and observed the tool result, but a later model request failed
  because the selected Bedrock model was unavailable to this account. Real
  Claude SDK remote approval is now deliberately unsupported; Bash callbacks
  are denied because settings may override the effective working directory.
  Real SDK interruption remains unverified. The mock test does not establish
  provider outcomes. No API-billed SDK credential was available for this final
  release gate.
- Real Claude Code 2.1.126 with subscription login passed an interactive
  `AskUserQuestion` hook answer, exact Bash approve-once and rejection, and
  the Bosun read-only `python3 -c 'print("BLUE")'` approval reproduction.
  The Python command ran and Claude reported BLUE. A later Supervisor session
  completed ten consecutive remotely submitted turns, each with exact
  `UserPromptSubmit` hook verification and a structured result. The varied
  prompts included multiline text, Unicode, and a long collapsed paste.
  Four of ten rendered composers differed from the submitted text in the final
  complete workflow. The same session then completed Ctrl+C interruption and
  a remote follow-up, a typed question and remote answer, an exact Python
  approve-once, an exact rejection, and a prompt after rejection. Claude
  reported the rejected tool's turn as `interrupted`; bridgectl returned that
  structured result. This version has no `Interrupt` hook, so Ctrl+C
  confirmation is observational. A client cursor saved after turn five replayed
  34 events after simulated Bridge reconnection without a gap. Bridgectl and
  Claude remained running; this was not a bridgectl restart. This is historical
  pre-release-gate evidence. The release candidate disables remote prompt and
  turn control for 2.1.126 because its verifier timeout can fail open.
- Real Claude Code 2.1.341 with subscription login completed ten consecutive
  remotely submitted turns with ten exact hook verifications and structured
  results; three rendered composers differed. The varied prompts included
  multiline text, Unicode, and a long collapsed paste. The same session then
  completed Ctrl+C interruption with an `Interrupt` hook for the exact native
  prompt ID, a follow-up, a typed question and remote answer, exact Python
  approve-once and rejection, and a prompt after rejection. Claude restored
  the cancelled remote prompt to the composer; bridgectl cleared only that
  matching draft. It replayed 34 events after a cursor saved at turn five,
  with no gap.
- Real Claude Code 2.1.346 repeated the complete ordinary interactive
  workflow with the release hook gate active: ten consecutive remote turns
  with ten exact hook checks and structured results, three rendered-composer
  mismatches, 34 replayed events after cursor 26, confirmed interruption and
  a completed follow-up, a remote typed answer, exact Bash approve-once and
  rejection, and a completed prompt after rejection. The approved harmless
  Python operation printed BLUE. No unexpected prompt execution, incorrect
  approval decision, or `delivery_unknown` was observed in this run.
- The pinned Claude Code 2.1.332 package completed the same ordinary
  interactive workflow in an isolated retry: ten hook-verified remote turns,
  two rendered-composer mismatches, 34 replayed events, interruption and a
  completed follow-up, a remote question answer, exact approve-once and
  rejection, and a prompt after rejection. The first attempt ran concurrently
  with a separate real Claude verifier test and timed out after 30 seconds
  waiting for the SessionStart hook; it submitted no remote prompt. The
  isolated retry completed in 75 seconds with zero unexpected submissions,
  incorrect decisions, or unknown outcomes. Startup hook availability is
  checked at runtime before remote prompt control is advertised.
- The final release candidate repeated the complete 2.1.332 workflow through
  the production execution-mode wrapper. It delivered ten turns with ten
  exact hook verifications despite two differing rendered composers, replayed
  34 events, and completed interruption, question response, approve-once,
  rejection, and a prompt after rejection. The wrapper forwards the exact
  guard only for adapters that provide it, and a missing required Claude
  guard disables remote terminal control.
- Claude Code 2.1.346 also passed the complete workflow through the production
  execution-mode wrapper: ten exact hook-verified turns, three differing
  rendered composers, 34 replayed events, interruption and continuation,
  question answer, approve-once, rejection, and a prompt after rejection.
- On the final source candidate, a fresh Claude Code 2.1.346 run again passed
  ten of ten exact hook-verified ordinary interactive turns, three rendered
  composer differences, 34 replayed events, confirmed interruption and
  continuation, typed question response, exact approve-once, exact rejection,
  and a completed prompt after rejection. A real Codex 0.175.0 run passed
  relay prompt/interruption, direct question acknowledgement, exact Python
  approve-once with command completion, and exact rejection acknowledgement.
- Real Claude Code 2.1.332, 2.1.341 and 2.1.346, using subscription authentication in
  isolated repositories, each blocked a harmless prompt before model output
  when the `UserPromptSubmit` verifier crashed, timed out, or was unavailable.
  The provider's print-mode JSON marked these responses `is_error=false`, but
  its result explicitly reported that the operation was blocked by the hook.
- The release gate probes the configured Claude launcher, including a
  configured Node script, and accepts only Claude Code version output. A
  Node runtime version cannot enable blocking-hook capability. Unit tests
  cover Node launchers with old and supported Claude versions.
- In the two final complete-workflow attempts (one per version), 32 remote
  prompts were delivered, 20 initial-turn prompts were independently checked
  against exact hook content, zero operations ended `delivery_unknown`, zero
  unexpected prompts executed, and zero incorrect approval decisions were
  observed. Earlier exploratory attempts are part of the record: they exposed
  a missing journal source, stale native prompt correlation, collapsed-paste
  framing, an `Esc` interrupt that did not stop the turn, one older-version
  Ctrl+C outcome that remained unknown, and a test that wrongly expected
  rejected tools to complete normally. Those probes were fixed or explicitly
  fail closed. Their total attempt count was not retained, so the two-run
  numbers are not a cumulative reliability estimate.
- Bridgectl restart preserves prompt, decision, answer and event records but
  cannot reattach to either provider's old callback connection. Bridge can
  replay saved events and see `delivery_unknown`; it must start a new session
  or escalate unresolved operations. Network disconnect from Bridge while
  bridgectl and the agent continue running is recoverable by event cursor.

## Sources and Bridge boundary

- [Codex app-server protocol](https://developers.openai.com/codex/app-server)
- [Claude Agent SDK streaming](https://code.claude.com/docs/en/agent-sdk/streaming-vs-single-mode)
- [Claude Agent SDK permissions and input](https://code.claude.com/docs/en/agent-sdk/user-input)
- [Bridge #93](https://github.com/orchael/bridge/issues/93) owns MCP tool
  exposure, authorization, controller leases, persistent orchestration and
  audit. Bridgectl owns the provider process, exact pending requests and
  event sequence. Bridge currently lacks the new MCP operations.

## Preparing a managed Linux desktop

Run the following as the account that owns Claude Code's state, before
starting Claude or the Bridge daemon. Use a dedicated, empty directory.
Review its ownership and the people who can add future hooks before opting in.

```sh
bridgectl provider trust-claude-workspace /workspace
```

The command records trust for exactly that directory in the user's default
`~/.claude.json`. If the managed image gives group or ACL writers access to
`/workspace`, review those writers first. Only when all are trusted, pass
`--allow-shared-workspace` for that exact path. The command rejects unsafe
paths and state, other configured Claude homes, and conflicting trust decisions.
It preserves existing settings and works when run again. It does not grant a
Bridge project, change a sandbox or approve a tool. A Codex read-only profile
still prevents edits. Choose a profile with the intended workspace access
during provisioning and keep approval checks for operations outside that scope.

On Linux, remote starts in `/workspace` require a real root directory
without world-write permission. A subdirectory must resolve inside that
root. The checks include equivalent paths and apply to
both manual and service-account project approvals. Keep its parent and
all workspace writers under trusted administration.

For launches managed by bridgectl, Codex gets
`-c check_for_update_on_startup=false`, Claude gets `DISABLE_AUTOUPDATER=1`
and OpenCode gets `OPENCODE_DISABLE_AUTOUPDATE=1`. These settings apply to
the child processes. Keep version changes explicit with `bridgectl update agents`.
No automatic keypress dismisses login, trust, permission or upgrade dialogs.

## Verifying a fresh session

Wait for idle and `structuredPromptSupported` before sending the first
prompt. A running process can still be initializing. Verify the exact turn
result before sending another prompt.

Claude Code can leave `esc to interrupt` in its footer after finishing.
The adapter checks a verified submission, the Stop hook's final message
and a stable final screen. A terminal interrupt receipt only confirms the
write. For an observed interruption, bridgectl can also recognize an exact
restored draft after a clean, hook-verified submission. A different draft
must remain untouched.

If evidence stays inconclusive, look for `terminal_stop_unconfirmed`
or `terminal_interrupt_unconfirmed` in the event journal. The exact result
is then `unknown`. The original turn keeps the input lock until reconciled.
Inspect the session before retrying work. Do not replay a write based on
a timeout.
