---
title: CLI Reference
---

The main CLI is `bridgectl`. Build it with `make build-cli`.

## Start an agent

```bash
bridgectl "$PWD"             # use effective settings for this directory
bridgectl                    # use the current directory
bridgectl --project crew     # use a named user project
bridgectl --provider codex . # override the configured provider
```

See [agent launch configuration](configuration.md#agent-launch-configuration)
for user defaults, directory settings, optional repository overrides, Bridge
login, prelaunch scripts, and secret injection.

## Browser access

```bash
bridgectl web start
bridgectl web status
bridgectl web stop
```

The browser app listens on `127.0.0.1:41837` and uses the local daemon.
Use `--port` on all three commands to select another port. Use `--app-dir`
on `web start` to point to a built companion outside the current checkout.
The [browser access guide](../guides/web-ui.md) covers building the companion
and serving it over Tailscale HTTPS.

## Verify launch configuration

```bash
bridgectl config verify                 # projects.yaml + .bridgectl.yaml for $PWD
bridgectl config verify ~/work/crew     # check what a launch in that directory uses
bridgectl config verify --full          # also check the server environment
bridgectl config verify --file ./p.yaml # check another user configuration file
bridgectl config verify --full --server-config /etc/bridge.yaml
```

`config verify` checks two files:

- the user configuration, `projects.yaml` (a missing default file is fine;
  a missing `--file` is an error);
- the repository `.bridgectl.yaml` that a launch in the directory would use:
  the nearest one from the directory up to its Git root. No repository file
  is fine.

Both are parsed strictly, so unknown or misspelled keys are reported. It also
rejects multiple YAML documents in one file, and validates `shell`,
`timeout` (a positive duration), `setup`, `env` keys,
directory keys, project paths, `secrets.aws.names`, and the repository file's
`version: 1` and its `update` section (see
[Updates](#updates)). A project without `path` is a valid alias for use with an
explicit directory.

`--full` also checks the environment the server launches agents in:

- every `directories` key and project `path` exists;
- each `timeout` fits the server's `repo_setup.max_timeout` (15m by default),
  read from `--server-config`, else the service's own `--config` (relative to
  the service's working directory), else the usual server config discovery
  evaluated with the service's environment. Variables in the server config
  expand with the service's environment too. A selected server config that
  cannot be loaded is reported as a failure, even when no timeout is set;
- the secrets each launch location gets can be retrieved by the server. For
  the requested directory and every configured directory and project path,
  verify resolves the settings a launch there receives with the server's own
  resolver: `defaults`, the project matched by path or `remote`, the
  `directories` entry, and the repository file. Inherited secrets are
  therefore checked in every directory that inherits them, and a project
  matched by `remote` is checked in the clone being verified. Each location
  is probed separately, because the server filters PATH per repository.
- The server's side of that resolution uses what the server reads: its own
  `projects.yaml` (found with the service's `XDG_CONFIG_HOME` and `HOME`;
  `--file` is used instead, as if the server loaded it) and its
  `repo_setup.config_path`. When the server config sets
  `repo_setup.enabled: false`, the server ignores configured secrets and none
  are probed.
- The probe uses the installed service's environment. On macOS this is the
  loaded launchd job's environment, including inherited variables, or the
  launch agent plist's
  `EnvironmentVariables` when the job is not loaded (reported as what the
  service gets when it starts). On Linux it is the actual environment of the
  running `bridge.service` or `bridgectl.service`, chosen the same way
  `bridgectl server start` chooses, so `EnvironmentFile=` and
  `UnsetEnvironment=` apply; a stopped or ambiguous service is reported as
  unavailable. The probe adds the location's configured `env`, selects
  `env-secrets` with the daemon's trust rules (absolute PATH entries only,
  nothing inside the repository), and runs the same
  `env-secrets aws ... --no-shell` wrapper a launch uses, from that directory.
  Output from `setup` and the login shell it runs in is not reproduced, and
  verify says so for locations that use them. A probe gets the daemon's 30s
  preflight deadline; one that times out, or is interrupted with Ctrl-C, has
  its whole process group killed. Values are never printed. With no installed
  service, the shell's environment is used and the output says that server
  credentials were not verified.

The command exits non-zero if any check fails.

## List providers

```bash
bridgectl provider list
bridgectl provider list --remote my-host.example
```

This prints provider names, one per line in alphabetical order. With a running
local server, it asks for registered names without waiting for health or version
checks. When the local server is stopped, it reads the discovered server config
and detects installed provider CLIs from the current `PATH`; it also includes
generated permission presets and `echo`. The offline list reflects this shell's
environment, which can differ from the server's environment. `--remote` still
requires a reachable server and the usual client credentials.

## Updates

Update an apt or Homebrew installation, restart the server on the new
version, and check the result:

```bash
bridgectl update
bridgectl update --version 1.5.0
bridgectl update --force           # update even with active sessions (ends them)
```

`update` runs in four steps:

1. **Session check.** It lists the local server's sessions across all projects.
   If any are starting, running, attached, or stopping, it prints them and
   exits without changing anything, because restarting the server ends them.
   `--force` continues anyway. A server process that is alive but does not
   answer, or whose sessions cannot be listed, also stops the update unless
   `--force` is given. A responding server older than 1.9.5, or a dev build
   that reports no version, also stops the update unless `--force` is given:
   such a server does not refuse new sessions during the update or list
   sessions still in setup, so one could start between the check and the
   restart. When no sessions are active, restart it the way it was started:
   `bridgectl server stop` and `bridgectl server start` for a service-managed
   server, or `bridgectl server stop --direct` and its original start command,
   flags, and environment for one no service manages. Then rerun `update`. `update` also records which service owns the
   server process at this point.
2. **Package upgrade.** The command verifies that the running binary belongs to
   the `bridgectl` apt package or Homebrew cask before changing anything. Apt
   refreshes package lists and installs the latest available package, or the
   exact requested version if it exists in a configured repository; an explicit
   version may downgrade the package. It skips installation when the installed
   version matches the selected repository version or is newer. Homebrew
   refreshes its tap, compares the installed cask with the tap version, and
   skips installation when the selected version is already installed. For an
   exact Homebrew version, bridgectl creates a temporary cask from that
   release's archive and checksum, then installs it through Homebrew. A
   Homebrew downgrade below 1.9.4 is refused while the installed launch agent
   starts the server with `--direct`, which older releases do not accept;
   remove the agent first with `bridgectl server uninstall-agent`. On macOS,
   an existing launch agent plist is updated to the new Caskroom binary path
   while keeping its environment. Manual and source builds are not
   self-updated.
3. **Server restart.** The version check, restart, login, and doctor all use
   the package-owned binary (`/usr/bin/bridgectl` for apt, the Caskroom binary
   for Homebrew), not whichever `bridgectl` is first on `PATH`. When the server
   reports a different version from that binary, or the package manager
   stopped it, `update` restarts it through the service that owns the server
   process, then waits up to 60 seconds for it to report the new version:
   - Linux: the systemd user unit, under your own user manager, whose cgroup
     contains the server process,
     `bridgectl.service` (including the old `bridge.service` alias), with
     `systemctl --user daemon-reload` and `systemctl --user restart`.
   - macOS: the `bridgectl server install-agent` launch agent, when its job
     runs the server process, with `launchctl bootout` and `launchctl
     bootstrap`. The Homebrew cask's uninstall step boots the agent out during
     an upgrade; `update` bootstraps it again.

   Before restarting it lists sessions again; if any started while the package
   manager ran, it stops (unless `--force`) and leaves the old server running,
   so rerun `bridgectl update` once they finish. The service recorded in step
   1 is reused only to bring back a server the package manager stopped; a
   running server, including one that replaced the original during the
   install, must be owned by a verified service at restart time. A server no
   service owns, such as one started by hand or auto-started by a session without an enabled service, is
   not restarted,
   because its original flags cannot be reconstructed; `update` exits with an
   error that says how to restart it. A server that already runs the installed
   version is left alone, so rerunning `update` after an earlier package-only
   upgrade just restarts the stale server (when that server is 1.9.5 or
   newer; see step 1). For a server no service owns, the error suggests
   `bridgectl server stop --direct`.
4. **Doctor.** `doctor` runs on the package-owned binary and shows the
   installed and server versions. Skip it with `--doctor=false`.

To also run Bridge login after updating, or to change the doctor default, add
an `update` section to the same repository `.bridgectl.yaml` file used for
pre-agent `setup` scripts:

```yaml
version: 1
setup:
  - echo "repository ready"
update:
  login: true
  doctor: true
  bridge: https://bridge.orchael.com
```

`login` defaults to `false`, `doctor` defaults to `true`, and the Bridge origin
defaults to `https://bridge.orchael.com`. Use `--config <path>` for another
repository setup file, or override individual settings with `--login`,
`--doctor`, and `--bridge`. Login runs after the restart and uses the existing
enrollment unless you explicitly re-enroll with `bridgectl login --force`. A
failing restart, login, or doctor check makes `update` exit with an error.

Update the npm agent CLIs in the user provider runtime:

```bash
bridgectl update agents                   # Claude, Codex, OpenCode
bridgectl update agents codex             # latest published Codex
bridgectl update agents claude --version 2.1.296
bridgectl update agents all --claude-version 2.1.296 --codex-version 0.162.1
bridgectl update agents all --runtime-dir /opt/bridgectl
```

The command queries npm for exact package versions and installs them in a
sibling staging directory with `corepack pnpm add --save-exact --prod`. It
verifies selected binaries before replacing the live runtime files and restores
the previous files if the replacement fails. Concurrent updates to the same
runtime wait on a lock so neither update discards the other. When the runtime
directory is missing or empty, the command creates a minimal `package.json`
and installs the selected agents. An existing directory with other files but
no `package.json` is rejected to avoid overwriting a partial runtime. The user
running the command must be able to write there. Pause new session launches
while the runtime files are replaced.
Before upgrading OpenCode from v1, check the discovered server `bridge.yaml`.
If `providers.opencode.binary` points to `opencode-ai` or its `args` are empty,
set `binary: "./node_modules/.bin/opencode"` and
`args: ["--standalone"]`. Remove an `OPENAI_API_KEY`-only `required_env` if the
daemon will use Anthropic credentials. The updater refuses a v1 OpenCode
configuration before changing the runtime. After updating OpenCode, restart
the daemon when its sessions can be stopped so it loads the new configuration.
The default directory is `runtime.provider_root` from the discovered server
config when set, otherwise `$XDG_DATA_HOME/bridgectl/providers` or
`~/.local/share/bridgectl/providers`. Configure `runtime.provider_root` if
you use a custom directory so the daemon launches the updated CLIs.

The daemon uses the same directory. At startup, a provider whose `binary` is a
bare name such as `codex` runs `node_modules/.bin/codex` from the runtime when
that copy answers `--version` or is still running after the 3-second check (macOS and Linux; Windows uses
`PATH`), so agents installed here work even if the
daemon's `PATH` does not include them. If the runtime copy is missing the
daemon uses `PATH`. If the copy is present but broken, the daemon logs
`provider runtime binary failed its version check; using PATH instead` and
uses `PATH`. If the copy is only slow to answer (for example on a cold start
while the machine is busy), the daemon logs
`provider runtime binary was slow to answer its version check; using it anyway`
and still launches the runtime copy. Absolute and `./`-relative `binary` paths are used as written.
`bridgectl provider list` without a running daemon follows the same rules.
`--version` requires one agent; an all-agent update can pin individual agents
with `--claude-version`, `--codex-version`, or `--opencode-version` while the
others use npm's latest version. Gemini uses the native `agy` binary and is
outside this npm update command. Re-running the packaged
`install-provider-runtime` script restores the versions pinned in that
package's manifest.

## Start a session

Auto-starts a local server if needed, creates a new session, and attaches your terminal:

```bash
bridgectl session start [directory]
bridgectl session start --provider codex ~/repos/my-project
bridgectl session start --timeout 1h .
```

| Flag | Short | Default | Description |
| --- | --- | --- | --- |
| `--provider` | `-p` | `claude` | AI provider: `claude`, `codex`, `opencode`, `gemini`, `echo`. |
| `--timeout` | `-t` | `30m` | Session timeout. |
| `--no-tty` | | `false` | Run without a terminal (for scripting and tests). |

The directory argument defaults to `.` if omitted. Press **Ctrl-]** to detach without stopping the session.

Bare local `bridgectl [directory]` checks for live sessions in that directory first.
When it finds any, it shows their status and prompts you to select one, start
a new session, or cancel. Selecting a controlled session offers observe or
take over. Without a terminal, use `session start` to create a new session or
`session attach <id>` to attach to an existing one. Bare launches with
`--remote` create a new session; use `session attach --remote <host> <id>`
to choose a remote session.

## Server Commands

```bash
bridgectl server init
bridgectl server start
bridgectl server status
bridgectl server stop
bridgectl server start --direct --config ./bridge.yaml
bridgectl server stop --direct
bridgectl server issue-client --name <client-name>
bridgectl server renew-cert
```

`server start` and `server stop` use the configured systemd user unit on Linux
(`bridge.service` or `bridgectl.service`) or the installed launch agent on macOS.
They never fall back to the direct process commands: if the unit or agent is not
installed, or `systemctl`/`launchctl` fails, the command exits with an error that
names the failure, how to fix it (for example
`bridgectl server install-agent --start` on macOS, or
`systemctl --user enable --now bridgectl.service` on Linux), and the `--direct`
commands to use instead. Use `--direct`
to run the foreground server or signal its PID, including when testing with a
separate state directory. When `BRIDGECTL_STATE_DIR` is set, `server start` and
`server stop` require `--direct` so they cannot control the installed service.
Server configuration flags apply only with `--direct`
when a managed service is installed; configure the service itself for managed
starts. The packaged systemd unit and installed launch agent invoke
`server start --direct` to avoid delegating back to their managers.
The old `bridge.service` package name is an alias of `bridgectl.service` and
does not start a second server. A masked alias is skipped when the canonical
unit is loaded; desktopctl hosts may retain that mask during migration.

Local session startup also starts an enabled Linux user unit when its server is
stopped, allowing the unit to load `agents.env` and its other environment files.
With no enabled unit or no available systemd user bus, sessions retain direct auto-start. An isolated
`BRIDGECTL_STATE_DIR` always uses direct auto-start. If a direct server is
already running while a unit is enabled, session startup reports the conflict;
finish its sessions before switching to the user service.

Common server flags:

| Flag | Description |
| --- | --- |
| `--listen <addr>` | Enables secure TCP mode, for example `0.0.0.0:9445` or a Tailscale IP. |
| `--san <name>` | Adds DNS names or IP addresses to the server certificate. Repeat or pass comma-separated values. |
| `--config <path>` | Loads a YAML config. If omitted, the server checks user config locations. |
| `--db-path <path>` | Enables persisted session metadata and PTY history. |
| `--step-ca-url <url>` | Uses Step CA for server certificate issuance. |
| `--step-ca-root <path>` | Root certificate for the Step CA. |
| `--step-ca-provisioner <name>` | Step CA provisioner, such as `bridge-jwk` or `acme`. |

## Client Credential Commands

```bash
bridgectl client init \
  --step-ca-url https://ca-host:9443 \
  --provisioner bridge-jwk \
  --target bridge-host:9445

bridgectl client enroll \
  --target bridge-host:9445 \
  --ca ~/.config/bridgectl/certs/step-ca-root.crt \
  --cert ~/.config/bridgectl/certs/<name>.crt \
  --key ~/.config/bridgectl/certs/<name>.key

bridgectl client renew
```

`client init` obtains an mTLS certificate. When `--target` is set, it also enrolls a JWT public key with the target bridge server.

## Session Commands

`session list` shows sessions from every project, grouped under a
`PROJECT: <id> (<n> sessions)` heading per project, so you do not need to know
project IDs to find a session. Pass `--project <id>` to list one project as a
single table (`--project local` matches the previous default). A JWT scoped to
one project still lists only that project.

```text
PROJECT: local (1 session)
SESSION ID                            PROVIDER    STATUS      INTERACTION             CREATED
5b0c…                                 claude      running     idle                    16:02:11

PROJECT: web (1 session)
SESSION ID                            PROVIDER    STATUS      INTERACTION             CREATED
9e41…                                 codex       attached    working                 16:05:40
```

`session list` displays runtime `STATUS` and provider `INTERACTION` separately.
Claude and Codex enable structured reporting by default. See
[Session Status](../guides/session-status.md) for the states and capabilities.
The automatically configured `session report-claude-hook --config <private-file>`
helper accepts Claude hook JSON on stdin and reports only metadata to the local
session observer; it does not grant permissions or answer questions.

```bash
bridgectl session list
bridgectl session list --project local
bridgectl session watch <session-id>
bridgectl session attach <session-id>
bridgectl session attach --take-over <session-id>
bridgectl session attach --release <session-id>
bridgectl session stop <session-id>
bridgectl session diagnose <session-id>
bridgectl session diagnose <session-id> --json
```

Only one client controls (writes to) a session at a time. If another client,
such as a Bridge web tab or another terminal, already controls it,
`session attach` exits with:

```text
Another client is controlling this session.
Watch instead:   bridgectl session attach --observe <session-id>
Take control:    bridgectl session attach --take-over <session-id>
```

(`--remote <host>` is included in both commands when you used it.) While
attached, control changes are reported in plain words:
`You now control this session.` after a successful `--take-over`,
`Another client took control. You are watching.` in the client that lost
control, `Another client now controls this session.` for watchers, and
`No client controls this session now.` when the controlling client releases it.
Client IDs are logged only at debug level.

When stdout is a terminal, `session attach` and `session watch` clear the
local screen once the server confirms the attachment, so text left by the shell
cannot mix with the redrawn session. If earlier output is no longer available
(a replay gap), the client clears the screen again and draws the server's
current-screen checkpoint, followed by live output. The notice
`[bridgectl] Earlier session output was no longer available, so the current
screen was redrawn.` is printed on stderr after the terminal is restored, not
inside the application's screen. When stdout is not a terminal, no control
bytes are written and the notice is printed immediately on stderr.

Remote session commands accept:

| Flag | Description |
| --- | --- |
| `--remote <host[:port]>` | Remote bridge host. Port defaults to `9445`. |
| `--cert <path>` | Client mTLS certificate override. |
| `--key <path>` | Client private key override. |
| `--jwt-key <path>` | JWT signing private key override. |
| `--server-name <name>` | TLS server name override when dialing by IP or alternate DNS name. |

### session diagnose

`session diagnose` reports what the local bridgectl server currently believes
about one session, for developers and AI agents debugging a mismatch with
Bridge or another replica. The daemon builds the report (`DiagnoseSession` RPC)
from its Supervisor state plus the control client's local status and revision
files. It does not read telemetry, Bridge, terminal output or logs, and it never
infers interaction state. Against a daemon that predates the RPC (for example
one not yet restarted after an upgrade), the command builds the same report
locally from `GetSession`.

- It is a **snapshot of current authoritative state, not an event replay.**
- It works the same when Bridge is unavailable or not enrolled, opens no port
  and sends nothing to Bridge. With `--remote <host>` the report describes that
  machine's daemon (its control status and revisions); `bridgectl_version` is the
  daemon's version.
- **Privacy boundary:** the output contains no PTY output, transcript, prompts,
  responses, chain-of-thought, environment variables, credentials, OAuth
  material, filesystem contents or paths, session `error` text, control
  `last_error`, or client IDs (writer presence is a boolean). The only
  provider-supplied free text is the pending-request `id` (an opaque
  identifier, length-bounded, control characters removed). Provider pending
  *summaries* are deliberately **not** included, because they can contain
  working directories, full commands and credentials; only a boolean
  `summary_available` is reported.
- Unknown stays unknown: a value bridgectl cannot report is `null` (or
  `"unknown"` for enums), never a guess.
- Failure (malformed or unknown session ID, server not running) exits non-zero.
  With `--json` stdout carries `{"schema_version":1,"error":{"code":...,"message":...}}`;
  `code` is one of `invalid_session_id`, `session_not_found`,
  `server_unavailable`, `internal`.

Example `--json` output (pretty-printed here; the real output is one line):

```json
{
  "schema_version": 1,
  "bridgectl_version": "v1.2.3",
  "session_id": "11111111-1111-4111-8111-111111111111",
  "provider": "claude",
  "project_id": "proj",
  "status": "running",
  "exit_code": null,
  "created_at": "2026-03-01T10:00:00Z",
  "stopped_at": null,
  "interaction_state": "waiting_for_approval",
  "interaction_capability": {
    "interaction_state_supported": true,
    "approval_state_supported": true,
    "pending_summary_supported": true,
    "remote_response_supported": true,
    "structured_approval_supported": true
  },
  "interaction_updated_at": "2026-03-01T10:01:00Z",
  "interaction_last_report_at": "2026-03-01T10:02:00Z",
  "pending_request": {"id": "req-1", "id_sha256": "sha256:3f2a…", "type": "approval", "kind": "command", "summary_available": true},
  "lifecycle_revision_wire": 4,
  "interaction_revision_wire": 3,
  "interaction_revision_local": 7,
  "active_writer": true,
  "observer_count": 2,
  "control": {"state": "connected", "updated_at": "2026-03-01T10:59:50Z", "last_connected_at": "2026-03-01T10:59:50Z", "stale": false}
}
```

| Field | Meaning |
| --- | --- |
| `schema_version` | Always first. Fields of a published version never change; incompatible changes bump it. |
| `bridgectl_version` | Version of the bridgectl daemon that built the report. |
| `session_id`, `provider`, `project_id` | Session identity. |
| `status` | Supervisor `SessionState`: `starting`, `running`, `attached`, `stopping`, `stopped`, `failed` (`unknown` if unreported). |
| `exit_code` | Process exit code once recorded, else `null`. |
| `created_at`, `stopped_at` | RFC 3339 UTC, or `null`. |
| `interaction_state` | `working`, `waiting_for_input`, `waiting_for_approval`, `idle`, `unknown`. Independent of `status`. |
| `interaction_capability` | The five provider capability flags. `null` = capability unknown (server reported none); all `false` = explicitly unsupported, so `interaction_state` can only be `unknown`. |
| `interaction_updated_at` | Last change of interaction state or pending-request identity. Not a session-wide "last activity" time. |
| `interaction_last_report_at` | Last authoritative provider report, including repeats. |
| `pending_request` | `null`, or `{id, id_sha256, type (input\|approval), kind, summary_available}`. `id_sha256` is `sha256:` plus the digest of the original, untruncated request ID (`id` itself is bounded and sanitized). `kind` is a provider-assigned category from a fixed vocabulary: `command`, `file_change`, `tool`, `question`, `other`, or `unknown` (provider did not classify it; any other provider value is reported as `other`). `summary_available` is true when the provider supplied a summary; its text is never included. |
| `lifecycle_revision_wire` | Lifecycle revision last allocated by the Bridge control client for this session; `null` if it has none (not enrolled, or forgotten after a terminal state). |
| `interaction_revision_wire` | The interaction revision Bridge compares; `null` likewise. |
| `interaction_revision_local` | The Supervisor's own interaction revision. Not restart-durable and a different sequence from the wire revisions; never compare them to each other. |
| `active_writer` | Whether a writer is attached (boolean only). |
| `observer_count` | Read-only observers attached. |
| `control.state` | Local control status file: `not_provisioned`, `connecting`, `connected`, `disconnected`, `auth_rejected`, `unavailable`, or `unknown` (no file, unreadable, unrecognized). |
| `control.updated_at` | When that status last changed or heartbeated. |
| `control.last_connected_at` | Last time the control client was observed connected; kept across later failures and daemon restarts. `null` if never recorded (including status files from older bridgectl versions). |
| `control.stale` | `updated_at` is older than two minutes. A stale `connected` entry means no live client is behind it. |

Without `--json`, the same fields are printed as a short sectioned report
rendered from the identical model.

## bridge-ca (Deprecated)

:::warning Deprecated
`bridge-ca` is deprecated. Use `bridgectl server start` (auto-PKI) or [Step CA integration](../security/step-ca) for all new deployments. `bridge-ca` will be removed in the next major release. See [#154](https://github.com/orchael/bridgectl/issues/154).
:::

`bridge-ca` is a standalone certificate management CLI. It was the primary way to set up PKI before `bridgectl server start` gained auto-PKI support and Step CA integration was added.

For new deployments:
- **Single machine / development**: `bridgectl server start` auto-generates a self-signed CA and server/client certificates.
- **Multi-machine / production**: Use [Step CA integration](../security/step-ca) for automated enrollment, short-lived certificates, and renewal.
- **Existing enterprise CA**: Use the [filesystem provider](../security/existing-ca) with certificates from your PKI.

The `cross-sign` and `verify` subcommands remain available during the deprecation period as they have no equivalent in the current auto-PKI or Step CA workflows.

```bash
bridge-ca init          # Initialize a new ECDSA P-384 CA
bridge-ca issue         # Issue a server or client certificate
bridge-ca cross-sign    # Cross-sign an external CA for multi-tenant trust
bridge-ca bundle        # Build a trust bundle from multiple CA certs
bridge-ca jwt-keygen    # Generate an Ed25519 keypair for JWT signing
bridge-ca verify        # Verify a certificate against a trust bundle
```
