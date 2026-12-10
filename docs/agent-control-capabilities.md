# Agent control capability investigation (issue #361)

This matrix describes the checked-in integrations on 2026-12-09. A provider's
upstream API is not automatically a bridgectl capability. `Yes` means the
current adapter has a structured path; `limited` means only the stated case is
supported. A terminal prompt or ANSI screen is never evidence of a remote
control capability.

| Execution mode | Messages / results | New prompt | Question answer | Exact approval | Interrupt turn | Resume after bridgectl restart |
| --- | --- | --- | --- | --- | --- | --- |
| Plain Claude Code PTY | Terminal observation only | No structured submission | No | No | No | No |
| Claude Code with hooks | Hook state only | No | No | Limited: opt-in Bash `PermissionRequest` hook | No | No |
| `claude-chat` stream JSON | Assistant text and turn boundary | No persistent input channel | No | No | No | No |
| Claude Agent SDK streaming client (upstream) | Structured messages and result | Yes | `canUseTool` / user-input callbacks | `canUseTool` callback after provider policy | Yes | Provider session resume; adapter absent |
| Plain Codex PTY | Terminal observation only | No structured submission | No | No | No | No |
| `codex-app-server` TUI relay | Bounded activity and final result | `turn/start` only when idle | Limited: one non-secret question | Limited: complete command request with exact cwd and supported decisions | Yes, exact active turn through `turn/interrupt`; Bridge #93 must expose it | No |
| Direct Codex app-server client (upstream) | Structured item and turn events | `turn/start` | `item/tool/requestUserInput` | Request-bound JSON-RPC decision | `turn/interrupt` | `thread/resume`; adapter absent |
| OpenCode server | Structured SSE observation | Adapter not wired | No | No | `AbortTurn` in provider, not remote control API | No |

The production failure in #361 is consistent with a Claude session running
without the opt-in remote approval hook. Its `waiting_for_approval` hook state
does not imply `structuredApprovalSupported`. Bridge correctly rejected the
remote decision instead of typing into the terminal. The optional hook path is
restricted to Bash permission requests; it cannot supply prompt submission,
question responses, or a full conversation loop.

The first control adapter should use Codex app-server. Its documented
`thread/start`, `turn/start`, `turn/interrupt`, request-bound approvals and
`turn/completed` provide the required protocol primitives. The existing TUI
relay retains compatibility but cannot offer restart recovery of its owner
connection. A direct app-server session should be a separate explicit mode.
Claude's SDK streaming mode is the corresponding future mode for Claude. Do
not add SDK control flags to an existing interactive PTY session.

## Launching current modes

With a running local bridgectl server, start the current partially controllable
Codex relay with:

```sh
bridgectl session start --provider codex /path/to/repository
```

`codex-app-server` is a compatible provider alias. The session is a TUI
attached to an app-server relay; the new structured prompt and interrupt
operations are exposed to authenticated clients, not as new terminal commands.
gRPC exposes capability discovery and exact-turn interruption; prompt submission
currently uses the Bridge control `instruct` command. Read `GetAgentCapabilities` for the actual session
before attempting them. A competing local terminal writer prevents remote
control of that turn. On a TUI reconnect during an active turn, the relay uses
the authoritative `thread/resume` turns list to recover the active turn ID.
If Codex does not supply one unambiguous in-progress turn, interruption is
advertised as unsupported until a new turn ID is observed.

The existing Claude Code mode starts with:

```sh
bridgectl session start --provider claude /path/to/repository
```

It remains an interactive PTY, so there is currently **no command that starts
a fully remotely controllable Claude Code session**. Its optional Bash
permission hook does not provide prompt submission, questions, or turn
interruption. A separate Claude Agent SDK streaming mode is required.

## Sources and repository boundary

- [Codex app-server protocol](https://developers.openai.com/codex/app-server)
- [Claude Agent SDK messages](https://code.claude.com/docs/en/agent-sdk/streaming-vs-single-mode)
- [Claude Agent SDK user input and approvals](https://code.claude.com/docs/en/agent-sdk/user-input)
- [Claude Code headless mode](https://code.claude.com/docs/en/headless)
- [Claude Agent SDK permission order](https://code.claude.com/docs/en/agent-sdk/permissions)
- Local Bridge checkout: `api/mcp.go`, `api/session_control.go`,
  `control/protocol.go`, `docs/bridge-mcp.md`. Bridge currently offers MCP
  session start, instruction, wait, attention, response, approval and stop;
  its protocol v1 replicates lifecycle and interaction state. It does not
  carry the event and prompt protocol proposed in #361.

[Bridge #93](https://github.com/orchael/bridge/issues/93) owns the durable MCP
event loop, scoped delegation policy, persistent supervisor, leases, audit and
client skill. The local Bridge checkout confirms the existing MCP entry points;
the issue's new protocol requirements depend on bridgectl #361. Its persistent
supervisor belongs in Bridge, not here.

## Real provider evidence, 2026-12-10

- Codex CLI 0.172.0: `TestMAR66RealTUIWaiting` passed with a real non-secret
  question, structured response, duplicate rejection, and authoritative
  working/idle transitions. `TestIssue361RealCodexPromptAndInterrupt` passed
  with app-server prompt submission, an exact active turn ID, interruption,
  provider-reported interrupted outcome, follow-up prompt, and bounded final
  result. Both used temporary repositories and the existing authenticated
  account. They did not validate restart recovery or Bridge MCP delivery.
- Claude Code 2.1.126: a real `claude -p` invocation returned a structured
  JSON result of `BLUE`. The existing opt-in `PermissionRequest` Bash hook
  passed real approve-once and reject tests for a temporary `touch` command,
  with no local dialog answer. These are separate limited modes; no Claude
  remote prompt, question answer, turn interruption, or reconnection path was
  demonstrated.
- The Bosun read-only Python approval scenario from #361 remains untested on
  a real provider configuration. Its precise command was not present in the
  issue body, and this change does not make Claude PTY approval controllable.
