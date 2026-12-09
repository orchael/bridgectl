---
title: Configuration Reference
---

## Agent launch configuration

`bridgectl [directory]` reads user launch settings from
`~/.config/bridgectl/projects.yaml` (or
`$XDG_CONFIG_HOME/bridgectl/projects.yaml`). This file is optional. It is
separate from the daemon's `bridge.yaml`. A repository does not need a
`.bridgectl.yaml` file to use these settings.

```yaml
machine:
  name: marka-workstation
defaults:
  agent:
    provider: codex
  project:
    id: personal
  bridge:
    required: false
  setup:
    - export PATH="$PWD/node_modules/.bin:$PATH"
directories:
  "/home/me/work/crew":
    agent:
      provider: claude
    project:
      id: crew
    setup:
      - eval "$(mise env -s bash)"
projects:
  crew:
    path: ~/work/crew
    id: crew
    provider: claude
```

`defaults` apply everywhere. A `projects` entry can match its directory
or a normalized Git `remote`, and `directories` apply to that path and
its children. The nearest `.bridgectl.yaml` from the requested directory
through its Git root can override user settings. Explicit CLI flags win last,
including `--provider claude` and `--project local`. Directory-specific
`setup` replaces the global setup list; `env` maps merge by key.

`machine.name` is the user-chosen identifier shown for this installation in
Bridge. Both `bridgectl login` and login during agent launch use it; an
explicit `bridgectl login --name` wins. If absent, login falls back to the
daemon config's `name` and then the OS hostname. Keep the machine name stable
across projects.

`bridgectl --project crew` uses the named path when no directory argument is
given. An explicit directory always wins over that path. Legacy project IDs
remain accepted. `bridgectl init [directory]` creates an optional nonsecret
repository file and refuses to overwrite one.

Setup runs on the **agent execution host** before the provider starts. A
local daemon reads that user's `projects.yaml`; a remote daemon reads its
own user's file and repository file. A named project selected from a remote
client must exist with the same project identity on the remote host. Scripts
run in order with a two-minute
default timeout (15-minute maximum), and a failed script stops the launch.
Script output is not included in the error because it may contain secrets.
Use `shell: sh` or `shell: bash`, `timeout: 30s`, and `env:` to adjust
setup. A repository may override `setup` with its own list, including
`setup: []` to skip inherited scripts.

For AWS secrets needed only by the agent, configure a child-process wrapper
instead of exporting secret values from setup:

```yaml
defaults:
  secrets:
    aws:
      names: [my/agent/secret]
      region: us-west-2
      profile: work
directories:
  "/home/me/work/payments":
    secrets:
      aws:
        names: [payments/agent]
        region: us-east-2
        profile: production-readonly
```

`defaults.secrets` applies to all directories. The most-specific matching
`directories` entry replaces that secret source; repository `.bridgectl.yaml`
can replace it again. Each override replaces the entire secret source, so
repeat any required `region` and `profile` even when they match the defaults.
The daemon runs `env-secrets aws
--no-shell` on the execution host. Install `env-secrets` on the daemon's host
PATH before launching a project; a PATH added by repository setup cannot select
the credential-bearing wrapper. Install it with `npm install -g env-secrets`
([project instructions](https://github.com/markcallen/env-secrets)).

`bridgectl server install-agent` warns when `env-secrets` is missing, and
`make check-deps` checks for it. If a configured secret cannot be loaded, the CLI
does not start the agent. An interactive launch explains likely AWS
configuration issues and asks whether to retry once without the configured
secret sources. Declining cancels the launch. Noninteractive launches stop
without prompting. The retry does not modify saved configuration.
Run `bridgectl config verify --full` to confirm that the server can find
`env-secrets` and retrieve every configured secret source.

For wrapped sessions, the wrapper and agent use the host PATH and HOME rather
than PATH and HOME supplied by repository setup. The daemon checks
the secret source before creating the session and fetches again for the agent
child. Configure the execution host's AWS identity first. The secret values
are not put in CLI arguments, persisted session
metadata, or telemetry. A repository may override the secret source with its
own `secrets` block.
For Codex, use an existing native login, an execution-host `CODEX_AUTH`, or
inject `OPENAI_API_KEY`. Injecting `CODEX_AUTH` JSON through `env-secrets` is
not supported because it would require writing fetched account credentials
to an auth file. AWS environment credentials on the
execution host are passed to the session's `env-secrets` child for retrieval.

`bridge.required: true` makes an unavailable Bridge connection stop the
launch. A remote launch checks Bridge control on the execution host. Without
local enrollment, an interactive local launch asks whether to log in,
continue locally when allowed, or cancel, and points to
`https://bridge.orchael.com` for account creation. A noninteractive launch
never opens a browser or prompts. Without enrollment, it proceeds locally
when Bridge is optional and exits with a login instruction when Bridge is
required.

`session start` and provider shortcuts create a new session, including when
another session already runs in the same directory. Bare local `bridgectl` and
`bridgectl [directory]` look for live sessions in the resolved project and
directory. If any exist, an interactive menu shows each session's provider,
runtime and interaction status, and whether it has a controller. The user
can attach, observe, take control, start a new session, or cancel. With no
matching session, bare invocation starts one. If stdin is not a terminal,
bare invocation reports the existing session and asks the caller to use
`session start` or `session attach` explicitly. Bare `bridgectl --remote`
creates a new session; use `session attach --remote` to select a remote session.

`bridgectl server start` can load YAML from:

1. `--config <path>`
2. `~/.config/bridgectl/bridge.yaml`
3. `$XDG_CONFIG_HOME/bridgectl/config.yaml`
4. The platform user config directory

Flags override values from the config file.

## Minimal Local Config

```yaml
server:
  listen: "127.0.0.1:9445"

allowed_paths:
  - "/home"
  - "/tmp"

providers:
  codex:
    binary: "node"
    args: ["./node_modules/@openai/codex/bin/codex.js"]
    startup_timeout: "60s"
```

## Remote Step CA Config

```yaml
server:
  listen: "100.x.y.z:9445"
  san:
    - "machine.tailnet-name.ts.net"

step_ca:
  url: "https://ca-host.tailnet-name.ts.net:9443"
  root: "/home/me/.config/bridgectl/certs/step-ca-root.crt"
  provisioner: "bridge-jwk"
  provisioner_password_file: "/home/me/.config/bridgectl/step-ca-password"

allowed_paths:
  - "/home/me/repos"
```

## Important Fields

| Field | Purpose |
| --- | --- |
| `server.listen` | TCP bind address. If omitted and no `--listen` is set, local Unix socket mode is used. |
| `server.san` | Server certificate SANs used by remote clients for TLS verification. |
| `tls.ca_bundle`, `tls.cert`, `tls.key` | Explicit mTLS material for non-Step-CA deployments. |
| `auth.jwt_public_keys` | Static JWT issuer public keys. |
| `step_ca.clients` | Startup-loaded JWT public keys for known Step CA clients. |
| `sessions.max_per_project` | Per-project session limit. |
| `sessions.max_global` | Global session limit. |
| `sessions.event_buffer_size` | Per-session replay buffer size. |
| `input.max_size_bytes` | Maximum input payload accepted per write. |
| `providers.<name>.binary` | Provider executable. |
| `providers.<name>.args` | Arguments prepended when starting the provider. |
| `providers.<name>.transport` | Omit for native Claude/Codex structured reporting; `stdio` explicitly disables it; `opencode_server` selects OpenCode HTTP/SSE. |
| `providers.<name>.required_env` | Environment variables required before the provider is considered healthy. Ignored for `claude`, `claude-chat`, `codex`, and `codex-app-server`, which validate credentials themselves (see the authentication sections below). |
| `telemetry.source_id` | Stable bridge identity; generated privately when empty. |
| `telemetry.actor_id`, `telemetry.source_label` | Optional descriptive labels, not authenticated identities. |
| `telemetry.identity_key_file` | Private 32-byte HMAC key used for machine, directory, and repository pseudonyms. |
| `telemetry.kinds` | Retained event kinds; `[all]` enables the full redacted interaction stream. |
| `telemetry.flush_interval` | Maximum age of an active segment before sealing; defaults to `30s`. |
| `telemetry.max_disk_space` | Bounded local spool budget; defaults to `1GB`. |
| `allowed_paths` | Parent paths under which sessions may run. |

See [Interaction Telemetry](../guides/telemetry.md) for collector operation,
privacy behavior, and complete-capture configuration.

See [Session Status](../guides/session-status.md) for Claude hooks, Codex
app-server observation, and compatibility settings. Status reporting does not
require telemetry to be enabled.

## Provider Fallbacks

When `feature_flags.provider_fallbacks` is true, a provider can declare fallback providers:

```yaml
providers:
  claude:
    binary: "./node_modules/@anthropic-ai/claude-code/bin/claude.exe"
    fallbacks: ["codex"]
```

If `claude` is unavailable, the server can select `codex` for the session.

## Claude Authentication

Claude accepts an explicit credential in the environment or the credentials
the `claude` CLI stores for itself, checked in that order:

1. `CLAUDE_CODE_OAUTH_TOKEN` in the daemon or prepared session environment.
2. Any other environment source the CLI authenticates with: `ANTHROPIC_API_KEY`,
   `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_USE_BEDROCK`, or `CLAUDE_CODE_USE_VERTEX`.
   Only presence is checked; the cloud backends bring their own credentials.
3. `$HOME/.claude/.credentials.json` (`%USERPROFILE%` on Windows), holding a
   non-empty OAuth access token.
4. On macOS, the login keychain item for service `Claude Code-credentials`.

A `required_env` entry for `claude` is ignored: the provider owns this check so
a host authenticated through the CLI's own store is not reported as having no
credentials. Only the stored shape is validated, never server-side validity, so
a logged-out placeholder counts as unauthenticated.

bridgectl never seeds or rewrites Claude credentials — unlike Codex, which
bootstraps an `auth.json`. The CLI owns its store and reads it directly, so only
provider availability is decided here and no secret is read. The keychain probe
queries attributes only, never the secret, so it cannot raise an interactive
keychain prompt.

Home discovery uses the session's `HOME`, matching Codex. A daemon running
under a service account with its own `HOME` therefore sees that account's
credentials, not an interactive user's — set `CLAUDE_CODE_OAUTH_TOKEN` or
`ANTHROPIC_API_KEY` for headless installs.

## Codex Authentication

Codex selects credentials from the environment of the daemon or prepared
session. An already-running daemon does not inherit later client shell exports.
Home discovery uses that session's `HOME`, or its `USERPROFILE` on Windows.

1. Existing ChatGPT account credentials in `CODEX_HOME/auth.json`. When
   `CODEX_HOME` is absent, check `~/.codex/auth.json`, then
   `~/.config/bridgectl/codex-home/auth.json`. An explicit home is isolated.
2. A valid `CODEX_AUTH` JSON bootstrap, written to the explicit home or
   `~/.config/bridgectl/codex-home` with directory mode 0700 and file mode 0600.
3. `CODEX_API_KEY`, then `OPENAI_API_KEY`, then an existing API-key auth file.
   Environment API keys are written in native `auth.json` format.

The chosen file is the child process's credential source. Bootstrap/API-key
environment values are removed from its effective environment so they cannot
override account auth. A bootstrap is not rewritten over an existing account,
including after daemon restart. Codex can refresh the desktop's private copy.
Startup probes and session health use the same source selection.

Health is read-only: it verifies a credential source and rejects unreadable or
non-directory paths, but does not attempt bootstrap writes. A missing home under
an unwritable parent can therefore pass health and fail command preparation.
That failure is returned before Codex starts. Preparation also restores mode
0700 on an existing owned bootstrap directory, so health does not reject such a
directory solely because its current permission bits omit write access.

Validation checks JSON structure and nonempty access/refresh tokens, not whether
the remote account still accepts them. Malformed or absent credentials fall
through to the next source. If the server rejects a selected account, refresh
the desktop login or rotate its secret; bridgectl does not replay the session
with a billable API key. See [official Codex authentication documentation](https://learn.chatgpt.com/docs/auth).

To rotate the bootstrap, stop the daemon and provider sessions, replace the
daemon's secret environment, remove only the selected home's `auth.json`, then
restart. For the default search path, clear both native and managed auth files
when replacing all sources. No marker/fingerprint files need clearing; retain
other Codex state. On AI Desktops, `ai-desktops secrets reload` performs the
rotation and interrupts active sessions. `CODEX_AUTH` may still hold the old
snapshot after automatic token refresh; the local `auth.json` is authoritative.

## Persistence

Use `--db-path` to persist session metadata and PTY chunks:

```bash
bin/bridgectl server start --direct --db-path ~/.config/bridgectl/sessions.db
```

On restart, terminal session history can be replayed as terminal history.

Telemetry completeness checkpoints are automatic; no extra configuration is needed.
They report the selected capture policy and delivery losses. HTTPS upload batching
is independently capped at 1 MiB per request and 1,000 records. The local
`max_segment_bytes` limit remains 10 MiB by default; the repository smoke-test
`config.yaml` now uses that same limit. See [Telemetry](../guides/telemetry.md) for
checkpoint scope, fragment reconstruction, and retry behavior.

## Agent permission presets

Codex and Claude Code use the same provider naming pattern. Use the bare
agent name to inherit host settings, or add `-review` or `-edit` to select
a preset. The daemon automatically registers both presets for detected or
configured Codex and Claude providers, unless an entry with that name already
exists. Explicit configuration overrides the automatic entry.

| Preset | Codex | Claude Code |
|---|---|---|
| `inherit` | Host defaults | Host defaults |
| `review` | Read-only sandbox, no approval requests | Plan mode |
| `edit` | Workspace-write sandbox, on-request approvals | Accept Edits mode |

Claude Code configures its shell sandbox separately. Enable it in Claude
settings on the host if you need filesystem and network restrictions on
shell commands. Plan mode limits source edits through Claude's tools.
Codex's review preset sets its filesystem sandbox to read-only.

To override the automatically registered entries, add them to the daemon’s
`providers` map. Keep any existing executable paths and launcher arguments
when adapting the example. Automatic presets inherit the base provider’s
configuration; remove conflicting permission flags from its arguments.
Automatic presets are not created for stream JSON or OpenCode server transports.

```yaml
providers:
  codex:
    binary: codex
  codex-review:
    binary: codex
    agent: codex
    permission_preset: review
  codex-edit:
    binary: codex
    agent: codex
    permission_preset: edit
  claude:
    binary: claude
  claude-review:
    binary: claude
    agent: claude
    permission_preset: review
  claude-edit:
    binary: claude
    agent: claude
    permission_preset: edit
```

Restart the execution daemon and select a provider by name:

```bash
bridgectl session start --provider codex-review /path/to/checkout
bridgectl session start --provider codex-edit /path/to/checkout
bridgectl session start --provider claude-review /path/to/checkout
bridgectl session start --provider claude-edit /path/to/checkout
```

Each provider ID matches its own sessions. Starting with an ID that already
has an active session can reattach to it. The presets set launch defaults.
Managed agent settings and in-session changes still apply. Remove any
conflicting permission flags from the provider's args.

Use `/status` in Codex to check the active session. For structured Codex
sessions, set `logging.level: info` in the daemon config or start the daemon
with `--log-level info`. The daemon's `Codex thread permissions` event records the sandbox
and approval policy reported at thread start, resume, or fork.
