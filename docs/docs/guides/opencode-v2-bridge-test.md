---
title: OpenCode v2 Bridge acceptance test
---

## Why the launch differs

Codex and Claude Code keep a bridgectl PTY and also report structured
interaction state through their app-server and lifecycle hooks, respectively.
OpenCode v2 uses a terminal UI backed by a local service. Its default CLI can
attach to a shared background service that may have different credentials from
the bridgectl daemon. The `opencode` provider therefore launches the TUI with
`--standalone`, giving each bridgectl session a private service with the
session's environment. bridgectl currently captures OpenCode PTY output and
telemetry, but its interaction state remains `unknown` because no OpenCode v2
structured observer is wired into the supervisor. The older `opencode_server`
transport is incomplete and is not part of this acceptance test.

## Isolated production Bridge run

1. Install the repository's pinned provider CLIs, confirm
   `./node_modules/.bin/opencode --version` reports v2, and build this checkout's
   `bin/bridgectl`. Use a unique `DEV_STATE_DIR` and a scratch repository.
   Seed `DEV_STATE_DIR/bridge.yaml` from `config/bridge-repo-dev.yaml` before
   login. Never run the test against the installed bridgectl service.
2. Run `make dev-login DEV_STATE_DIR=<state> DEV_BRIDGE_URL=https://bridge.orchael.com`
   and approve the device in the intended Bridge organization. Confirm the
   isolated `whoami` reports that origin and organization. Record its
   installation ID and local telemetry source ID, without recording credential
   contents. The Bridge S3 ingestion source ID may differ from the local one;
   record both when auditing the archive.
3. In the isolated `bridge.yaml`, retain login's collector endpoint and
   credential-file settings. Set `telemetry.enabled: true`,
   `telemetry.kinds: [all]`, and `telemetry.include_redacted_text: true`.
   Use separate temporary XDG data, config, and cache directories for the
   OpenCode run. Keep them private.
4. Inject the OpenAI and Anthropic API keys into the **daemon process** using
   `env-secrets aws -s <secret> -r <region> --no-shell -- make dev-server-start
   DEV_STATE_DIR=<state>`. Check `server status`: `opencode` must be available.
   Do not print the daemon environment or the keys.
5. Run `make dev-session-opencode DEV_STATE_DIR=<state> DEV_REPO=<scratch>`.
   Use `/models` to select an available OpenAI model. Send a benign prompt
   that asks for a short answer, then a second prompt that reads only a
   deliberately created scratch file. Detach and confirm the session remains
   available. Reattach, confirm the response, and stop the session cleanly.
6. Start a **new** OpenCode session, select an available Anthropic model, and
   repeat the two prompts. Keep the same scratch repository and telemetry
   policy so the results are comparable. Record model IDs, session IDs, start
   and end UTC times, and any UI or provider error; do not record keys.
7. For each session, verify that Bridge shows the correct installation,
   provider, project, and lifecycle. Inspect local telemetry spool delivery
   status and confirm the production collector acknowledged the segments.
   Run the completeness audit described in the telemetry guide against a
   scoped S3 mirror. Record the session's completeness result and any gaps.
8. Give a later Codex or Claude Code analysis the session IDs, UTC window,
   source ID, redacted telemetry export or scoped S3 mirror, and completeness
   result. Ask it to check startup, prompt/response ordering, redraw volume,
   secret redaction, missing events, error surfaces, and differences between
   the two model runs. Treat incomplete capture as a finding, not proof that
   no bug occurred.

The run passes when both providers answer through the bridgectl terminal,
Bridge receives complete redacted telemetry for both sessions, and the
recorded evidence can be read after the sessions end. OpenCode's structured
interaction status is a separate follow-up, not a passing condition here.

## Run evidence: 2026-12-08

The repository build launched OpenCode v2.4.5 in an isolated scratch project
connected to production Bridge. Both keys came from a private AWS secret in
`us-east-1` through `env-secrets` child-process injection. Neither key was
printed or written to the scratch config. Installation, source, session, and
archive identifiers are intentionally kept out of this public repository;
retain them in the private run record for later analysis.

| Model | OpenCode result | Bridge S3 completeness |
| --- | --- | --- |
| `openai/gpt-5.4-mini` | Expected reply; idle outcome `succeeded` | Complete, 40 events, no missing ranges or drops |
| `anthropic/claude-haiku-4-5` | Expected reply; idle outcome `succeeded` | Complete, 29 events, no missing ranges or drops |

Production Bridge reported both sessions as `opencode`, project `local`, status
`stopped`. The archive includes provider output, terminal checkpoints, lifecycle
events, and one user-input event per session. A content-free scan of all five
downloaded batches found both expected test markers and neither API key.
`make test` and `make lint` passed locally. This test used one benign prompt per
model; the scratch-file, reattach, and interactive approval cases above remain
useful follow-up coverage. OpenCode still reports interaction state `unknown`.
