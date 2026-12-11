# Agent control capability matrix (#361)

Checked against bridgectl's adapters on 2026-12-11. Upstream support alone does
not make a capability available to Bridge. Every session reports its own
`GetAgentCapabilities` flags; Bridge must use those flags and the exact pending
request's `available_decisions` before presenting an operation.

| Execution mode | Prompt and messages | Questions | Exact approval | Turn interrupt | Durable replay | Restart resume |
| --- | --- | --- | --- | --- | --- | --- |
| Claude Code interactive PTY + hooks | Bounded terminal prompt delivery; final assistant message from `Stop` | One `AskUserQuestion` via exact hook callback (choice, multi-choice, free text) | Bash `PermissionRequest` only; exact command/cwd digest, approve once or reject | Documented Esc stop key delivered to PTY; outcome is observational and may remain unknown | 1024-event bridgectl journal when durable store is active | No: PTY and hook listener cannot be reattached after bridgectl restart |
| Claude Agent SDK structured | Streaming, multi-turn, assistant text and result | One `AskUserQuestion` callback at a time; choice, multi-choice, free text | `Bash` callback only, exact input digest, allow once or deny | SDK `interrupt()` for active turn | 1024-event bridgectl journal while process lives | No: SDK process and callback cannot be reattached after bridgectl restart |
| Codex interactive TUI relay | Bounded app-server activity, follow-up prompt while idle | One non-secret `requestUserInput` question | Supported command approvals only | Exact active turn | Conditional 1024-event journal when durable storage and event sink are active; relay process owns live responses | No |
| Codex direct structured app-server | Provider item/turn events, follow-up prompt while idle | One non-secret `requestUserInput` question when `default_mode_request_user_input` is explicitly enabled or a question has been observed | Complete provider command request with cwd, scope, reason, digest and supported decisions | Exact active turn | 1024-event bridgectl journal while process lives | No: owning app-server process is tied to bridgectl session |
| OpenCode | Existing observation | No adapter | No adapter | No remote control adapter | No | No |

The interactive Claude adapter and both structured adapters support a first-class prompt ledger, typed pending
request API, request-bound answer and approval, and separate stop-session API.
The Codex direct adapter receives an authoritative `turn/start` RPC result;
structured Codex launch flags for model, sandbox and approval policy are
translated to app-server configuration. Unsupported or unsafe TUI-only flags
fail session startup rather than being silently dropped.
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

`control_level` is `partial` for both structured modes because callback scope,
restart recovery and some provider operations are limited. Unsupported
operations fail closed. No adapter emits hidden model reasoning. A command
approval is never inferred from executable name.

The ordinary Claude Code session is also `partial`. Bridgectl uses its existing
bounded VT emulator to recognize the empty composer, while Claude's
`UserPromptSubmit`, `PermissionRequest`, and `Stop` hooks supply separate
provider signals. The prompt is recorded as `delivered` after the PTY write;
`UserPromptSubmit` is only an observed start because a later hook can still
block the prompt. `Stop` supplies a final-message candidate; a fresh, stable
idle composer confirms observational turn completion. Exact Bash decisions and one-question answers are delivered by a
session-local hook, with no persistent permission grant. The local Claude
dialog remains available and can win the race. Unsupported menus, multiple
simultaneous questions, ambiguous terminal states, and missing hook signals
fail closed. A local writer owns the PTY and blocks new remote prompts;
subsequent local input invalidates remote turn correlation. Terminal Esc
delivery is not reported as provider acceptance.

Claude Code 2.1.126 can render a predictive ghost suggestion in the idle
composer even when the session-local `promptSuggestionEnabled=false` setting
is supplied. The adapter verifies the complete pasted text before Enter and leaves a
follow-up in `delivery_unknown` if the suggestion obscures or alters the
composer. The [upstream environment switch](https://code.claude.com/docs/en/env-vars)
requires Claude Code 2.1.238 or later. An isolated Claude Code 2.1.341
session still rendered an idle placeholder and produced a mismatch between
the pasted prompt and the VT screen. Bridgectl withheld Enter. This may be
a terminal emulator rendering defect or a TUI input race; the provider hook
cannot validate the prompt until after submission. Reliable follow-up control
therefore remains unverified for ordinary Claude sessions.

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
  Claude approval, rejection and interruption remain unverified. The mock
  test does not establish those provider outcomes.
- Real Claude Code 2.1.126 with subscription login passed an interactive
  `AskUserQuestion` hook answer, exact Bash approve-once and rejection, and
  the Bosun read-only `python3 -c 'print("BLUE")'` approval reproduction.
  The Python command ran and Claude reported BLUE. The final assistant message
  comes from Claude's `Stop` hook. A real Supervisor session completed two
  remotely submitted prompts and returned two structured final results.
  Terminal interruption is delivery-only until the adapter observes a safe
  state transition. In a live 2.1.126 run, bridgectl delivered Claude's
  documented `Esc` stop key while the active-turn hint was visible, but the
  UI kept showing the turn as working and no completion or idle hook arrived.
  The outcome remained unknown and bridgectl refused a follow-up prompt.
  This is a current blocker for guaranteed remote interruption and continuation
  in ordinary interactive Claude sessions.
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
