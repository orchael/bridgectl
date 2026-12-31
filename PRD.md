# AI Agent Bridge - Product Requirements Document

## Local agent launch

The `bridgectl` entry point resolves agent provider and project from optional
user-level defaults and directory mappings, then optional repository
`.bridgectl.yaml` overrides, then explicit CLI flags. Users can launch an
agent in an arbitrary directory without adding a file to that repository.
Prelaunch scripts run on the agent execution host, with repository scripts
allowed to override user scripts. Missing Bridge enrollment is presented as
an interactive login or standalone choice when standalone use is allowed;
noninteractive startup never prompts. A configured required Bridge connection
fails closed. Explicit `session start` creates a new session. Bare local
`bridgectl` checks for live sessions in the selected directory and asks the user whether
to attach, observe, take control, start a new session, or cancel. The user's
launch configuration can assign a stable Bridge
machine name so login does not depend on the OS hostname. Secret values from an external secret source are injected
into the agent child process, not into persistent daemon configuration or
session metadata.

AWS secret sources can be configured as user-wide defaults and overridden by
directory mappings or repository config. When a configured source cannot be
resolved, bridgectl must not start the agent silently without those values. An
interactive CLI may offer a one-launch retry without configured secret sources;
noninteractive launches fail closed. Installers and setup checks diagnose
whether `env-secrets` is available on the execution host and explain how to
install it.

`bridgectl config verify [directory]` checks the user launch configuration
(`projects.yaml`) and the repository `.bridgectl.yaml` that a launch in that
directory would use (nearest from the directory up to its Git root), with the
same strict parsing for both. It validates shell, timeout, setup, env keys,
directory and project paths, secret source settings, and the repository file
version. `--full` also checks that configured directories and project paths
exist, that timeouts fit the server's `repo_setup.max_timeout`, and that the
secrets each launch location gets can be retrieved. For the requested directory
and every configured directory and project path, it resolves the effective
settings with the daemon's own resolver (defaults, project by path or remote,
directory entry, repository file) and probes in that directory using the
installed server service's environment plus the configured `env`, the
daemon's trusted-wrapper resolution, and the same `env-secrets ... --no-shell`
wrapper a launch uses. Setup and login-shell output is reported as unverified.
Without an installed service it says that server credentials were not
verified. Secret values are
never printed. The command exits non-zero when any check fails.

Acceptance criteria:

- A `projects.yaml` with `secrets.aws` blocks in `defaults`, `directories`, or
  `projects` loads for launch (regression: strict parsing rejected them).
- An empty `projects.yaml` loads as an empty configuration.
- A file with more than one YAML document is rejected rather than having its
  later documents silently ignored.
- Unknown keys in either file, including inside `secrets`, are reported as
  errors.
- A missing default `projects.yaml` or absent `.bridgectl.yaml` is not an
  error; a missing `--file` is.
- `config verify` without `--full` touches no directories, binaries, or AWS.
- `config verify --full` probes the effective secret source of the requested
  directory and of each configured launch location in that directory, so
  inherited secrets and remote-matched projects are covered.
- `config verify --full` applies configured `env` to the probe, expands the
  server config with the service's environment, loads an explicit
  `--server-config` even with no timeouts set, and kills a timed-out probe's
  process group.
- On macOS, `config verify --full` uses the loaded launchd job's environment
  (including inherited variables), even if its plist is gone, and says when it
  falls back to the plist of an unloaded job.
- `config verify --full` resolves secrets from the server's own
  `projects.yaml` and `repo_setup.config_path`, and probes nothing when the
  server has `repo_setup.enabled: false`.
- `config verify --full` never runs an `env-secrets` the daemon would refuse,
  such as one inside the repository.

## 1. Overview

The AI Agent Bridge is a standalone server and Go SDK that provides a secure, zero-trust communication layer between control-plane systems and AI agent processes running on local or remote machines.

It enables two primary consumers to orchestrate AI agents:

- **prd-manager-control-plane** - A Go HTTP API server that manages PRD projects, sessions, and agent workflows via Slack and CLI interfaces. Currently manages agent subprocesses in-process (via `internal/agent/Manager`).
- **ndara-ai-orchestrator** - A Go gRPC-based orchestrator that coordinates repo-level AI agents across machines using mTLS + JWT authentication. Dispatches tasks and streams events from agent daemons.

The bridge replaces direct in-process agent management with a networked, provider-agnostic daemon boundary that both projects can integrate via a shared Go SDK.

---

## 2. Problem Statement

### Current Limitations

1. **prd-manager-control-plane** manages agent subprocesses in-process (`exec.CommandContext`). Agent crashes can crash the API server. There is no reconnect/replay for event streams, no multi-provider support, and no remote agent capability.

2. **ndara-ai-orchestrator** has a well-designed gRPC + mTLS architecture for remote agent daemons, but the agent daemon (`agentd`) is a stub that does not actually supervise AI agent processes. It lacks provider adapters (codex, claude, opencode) and subprocess lifecycle management.

3. Neither project has a shared, reusable agent bridge. Each would need to independently solve agent subprocess management, provider abstraction, event streaming, and security.

### What the Bridge Solves

- **Failure isolation**: Agent crashes do not crash the control-plane processes.
- **Reconnect/replay**: Event streams support sequence-based resume.
- **Provider abstraction**: Codex, Claude, and OpenCode behind a single gRPC API.
- **Local + remote agents**: Same protocol for localhost and cross-network agents.
- **Zero-trust security**: Per-project CAs with cross-signing, mTLS, and short-lived JWTs.
- **Shared infrastructure**: One implementation, two consumers, consistent behavior.

---

## 3. Goals

- Provide a standalone bridge daemon that supervises AI agent subprocess lifecycles.
- Expose a gRPC API for session management, command routing, and event streaming.
- Support codex, claude, and opencode providers at launch.
- Implement zero-trust security using per-project CAs with cross-signing, mTLS, and JWTs.
- Support both local and remote agent communication from day one.
- Ship a Go SDK (`bridgeclient`) for integration by consumer projects.
- Provide durable per-session pub/sub replay so SDK clients can reconnect and receive events they missed while disconnected (while bridge process is alive).
- Provide a CLI tool for CA/cert management (`bridge-ca`).
- Enable AI agents to build web and mobile applications by running sessions inside the user's login environment with access to display servers, emulators, and user credentials.
- Support concurrent human observation of and interjection into active agent sessions without stopping the agent.

---

## 4. Non-Goals

- A first-party web UI is deferred but not excluded.
- AI model routing or selection (consumers decide which provider to use).
- Acting as a CI/CD system.
- SDKs for languages other than Go (protobuf definitions available for future stub generation).

---

## 5. Users

- **prd-manager-control-plane** - Integrates via Go SDK to replace `internal/agent/Manager` with bridge-backed agent sessions.
- **ndara-ai-orchestrator** - Integrates via Go SDK to add real agent subprocess management behind its existing `AgentDaemon` gRPC service.
- **DevOps/Platform Engineers** - Deploy and operate bridge daemons on agent host machines.
- **Security Engineers** - Configure and audit the zero-trust PKI infrastructure.
- **Human Operators** - Engineers who need to observe a running agent session in real time, optionally inject a correction or question, then return control to the automated flow without restarting the session.

---

## 6. Architecture

### 6.1 Components

```
┌─────────────────────┐
│  prd-manager-       │
│  control-plane      │
│  (HTTP API)         │
└────────┬────────────┘
         │ Go SDK (bridgeclient)
         │ gRPC + mTLS + JWT
         ▼
┌────────────────────────────────────────────────────────┐
│                   AI Agent Bridge                       │
│                   (bridge daemon)                       │
│                                                         │
│  ┌──────────────┐  ┌──────────────┐  ┌──────────────┐  │
│  │ codex adapter│  │claude adapter│  │opencode adapt.│  │
│  └──────┬───────┘  └──────┬───────┘  └──────┬────────┘  │
│         │ stdio           │ stdio           │ stdio     │
│         ▼                 ▼                 ▼           │
│  ┌──────────┐      ┌──────────┐      ┌──────────┐      │
│  │ codex    │      │ claude   │      │ opencode │      │
│  │ process  │      │ process  │      │ process  │      │
│  └──────────┘      └──────────┘      └──────────┘      │
│                                                         │
│  ┌─────────────┐  ┌──────────────┐  ┌──────────────┐   │
│  │ Session     │  │ Event Ring   │  │ Provider     │   │
│  │ Supervisor  │  │ Buffer       │  │ Registry     │   │
│  └─────────────┘  └──────────────┘  └──────────────┘   │
│                                                         │
│  ┌─────────────┐  ┌──────────────┐                      │
│  │ mTLS Server │  │ JWT Verifier │                      │
│  └─────────────┘  └──────────────┘                      │
└────────────────────────────────────────────────────────┘
                                ▲
                                │ Go SDK (bridgeclient)
                                │ gRPC + mTLS + JWT
                       ┌────────┴────────────┐
                       │  ndara-ai-          │
                       │  orchestrator       │
                       │  (gRPC)             │
                       └─────────────────────┘
```

### 6.2 Operational Modes

#### User Session Server (`bridgectl server start [--listen]`)

The bridge runs as the login user inside an interactive or graphical session. This is the only deployment mode. There is no separate system daemon.

| Property | Behaviour |
|---|---|
| Binary | `cmd/bridgectl` |
| Process context | Login session of the operating user |
| Windowing access | Full — inherits `$DISPLAY`, `$WAYLAND_DISPLAY`, `$XDG_RUNTIME_DIR` |
| Credential source | Inherits the user's shell environment and native CLI auth |
| Local access | Unix socket at `~/.config/bridgectl/server.sock`, no auth |
| Remote access | TCP with auto-generated mTLS + JWT (`--listen <addr>`) |
| Startup | Systemd user service (Linux) or LaunchAgent (macOS) |
| Persistence | Optional BoltDB session store (`--db-path`) |
| Intended operator | Any user who needs to run AI agents locally or expose them remotely |

**Why the login session is required**: AI agent CLIs (claude, codex, opencode, gemini) are user-space programs that need access to home directories, auth tokens, and on graphically-capable machines, running display servers and device emulators. A system daemon running as a service account cannot provide this without recreating the user's environment, which reintroduces all the trust problems mTLS is designed to eliminate.

**Remote access model**: when `--listen` is set, the server binds to the specified TCP address and generates PKI material in `~/.config/bridgectl/certs/` on first start. SDK clients authenticate with mTLS + JWT. Human operators authenticate using OIDC via `bridgectl server issue-client --oidc` (see Security Architecture). The server must be reachable via WireGuard or Tailscale; it must not be exposed to the public internet.

Remote operator CLI acceptance criteria:
- `bridgectl session` remote subcommands allow operators to override the TLS server name when a bridge server certificate is issued for a DNS name that differs from the dial address.
- Remote credential discovery prefers the current host's client certificate before falling back to other client certificates in the cert directory.
- `bridgectl server start` auto-loads the first available per-user config from `~/.config/bridgectl/bridge.yaml` or `$XDG_CONFIG_HOME/bridgectl/config.yaml` when `--config` is omitted, so local and remote operator commands target the same configured daemon.
- Same-machine `bridgectl` commands discover an already-running secure TCP server from local state without requiring remote host, certificate, key, or JWT flags; wildcard bind addresses are recorded as loopback dial targets for local clients.
- `bridgectl session list --remote` surfaces an actionable retry hint when JWT authentication fails and a `jwt-signing.key` in the current directory may be the intended credential.
- `bridgectl session list` without `--project` lists sessions from every project the caller's credentials can see (all projects for local and unscoped callers; a project-scoped JWT still sees only its project). Output is grouped under one `PROJECT: <id> (<n> session[s])` heading per project, projects sorted by ID and sessions within a project oldest first, so operators see every session without knowing project IDs. A session with no project is grouped under `(no project)`.
- `bridgectl session list --project <id>` keeps the single ungrouped table limited to that project, so scripts that pass the flag are unaffected. `--project local` reproduces the previous default.
- `bridgectl client renew` handles Step CA deployments where the HTTPS serving certificate chain differs from the Step CA root used for bridge certificate issuance, while rejecting expired client certificates before attempting renewal.

**Session persistence**: with `--db-path`, the server writes session metadata and PTY output chunks to a BoltDB file. On restart, `LoadHistory()` rehydrates sessions so SDK clients can reconnect and replay events they missed.

Session shutdown acceptance criteria:
- When the user-session server receives process termination from its service manager, it stops accepting new work, gracefully terminates active provider sessions, and persists each session's terminal state before closing the session store.
- Graceful server shutdown sends each active provider session its normal termination signal and waits up to the configured provider grace period inside a bounded server shutdown deadline before using forced termination as a fallback.
- Sessions stopped during graceful server shutdown must reload after restart as terminal session history, not as daemon-orphaned failures, so clients can reconnect and replay persisted output/state.

#### Human Interjection

Human operators can observe and interact with any running session without stopping it. The session model distinguishes two roles:

**Observer** (`--observe` flag on `bridgectl session attach`): receives the live PTY output stream and the full replay buffer. Multiple observers may be attached simultaneously. Observers cannot write input to the session.

**Active Writer**: exactly one client holds the active writer slot at a time. The writer can send input via `WriteInput` and resize the terminal via `ResizeSession`. By default, the client that calls `StartSession` becomes the active writer. A human operator can claim the writer slot with `bridgectl session attach --take-over <id>`, which transitions the previous writer to observer role. Returning control is done with Ctrl-] (detach key), which releases the writer slot and restores the previous active client.

Writer transition protocol:
1. Human runs `bridgectl session attach --take-over <id>`.
   The CLI opens an observer stream and waits for the server's `ATTACHED` event before calling `ClaimWriter` with force enabled. Input and resize requests begin only after the claim succeeds; a failed claim is returned as a command error.
2. Server sends a `WRITER_CLAIMED` event to all observers including the SDK.
3. Human types, resizes, or reads.
4. Human presses Ctrl-] or `bridgectl session attach --release <id>`.
5. Server sends a `WRITER_RELEASED` event to all observers.
6. SDK may re-claim the writer slot via `ClaimWriter` RPC.

Takeover acceptance criteria:
- A CLI takeover replaces an existing writer without a spurious permission error, preserves the previous client's observer stream, and can send input to the running provider.
- Once writer access is ready, the CLI synchronizes the session PTY with the current terminal size, including a resize that occurred while attachment or claiming was pending.
- Ctrl-] releases the new writer slot and exits cleanly. Failed attachment or writer claims return a command error and must not start forwarding terminal input.
- Failed observer attachments also return a command error.
- A stream that ends before acknowledging attachment returns a command error, including server-originated cancellation; local user cancellation remains a clean exit. Writer exit discards queued terminal input before restoring the terminal, so keystrokes cannot be interpreted by the parent shell.

Terminal gap acceptance criteria (#306):
- Each live PTY session keeps its current screen (VT emulator at the session size, fed under the same lock that assigns output sequences, not redacted, no scrollback, nothing persisted, released when output ends).
- When a viewer's cursor falls outside retained output, the Bridge terminal window reports `gap: true` with `data` set to a self-contained checkpoint of the current screen and `next_sequence` equal to the sequence it represents; later output continues in order. No wire-format change.
- `AttachSession` sends the same checkpoint as one `OUTPUT` event at the gap's `last_seq` instead of the retained suffix.
- With an idle full-screen app (Codex at a prompt), a viewer forced into a gap shows the current screen with no keystroke or repaint.
- Output after a checkpoint continues exactly as on an uninterrupted terminal: the checkpoint restores the main buffer underneath an active alternate screen, character-set designations and shifts, the active pen and link, saved cursor, scroll margins and origin mode, pending wrap, and any escape sequence or UTF-8 character split across the chunk boundary.
- Checkpoints over 64 KiB, terminals larger than 500x300, state that cannot be reproduced (custom tab stops, left/right margins, an unknown character set or pending single shift, an unterminated sequence over 4 KiB or one that already executed a control), recovered sessions and history sessions fall back to a gap without data.

Local attach redraw acceptance criteria (#307):
- On a terminal, `bridgectl session attach`/`watch` clear the local screen (soft reset, clear, home) after `ATTACHED`, so attaching from a shell leaves no shell characters in the redrawn app.
- On `REPLAY_GAP`, `session attach` and `session start` clear the screen and then draw the server's checkpoint (or live output when none exists); a gap shows a clean, possibly blank, screen followed by live output.
- The gap notice is printed on stderr after the terminal is restored (immediately when stdout is not a terminal), never inside the app's screen, and carries no sequence numbers (those are logged at debug level).

Writer message acceptance criteria (#308):
- An attach rejected because another client holds the writer slot (`ErrWriterConflict` / gRPC `AlreadyExists`) prints `Another client is controlling this session.` followed by the `--observe` and `--take-over` commands for that session (with `--remote` when used). The holder's kind is not reported because the server does not track it.
- Writer events print `You now control this session.` for the claimer, `Another client took control. You are watching.` for the client that lost control, and plain wording for watchers. No gRPC codes or client IDs appear in user-facing text; IDs are logged at debug level.
- Unit tests cover the error mapping and the event wording.

---

### 6.3 Deliverables

| Deliverable | Description |
|---|---|
| `cmd/bridgectl` | User-session bridge server and CLI |
| `cmd/bridge-ca` | CA and certificate management CLI |
| `pkg/bridgeclient` | Go SDK for consumer integration (gRPC client) |
| `pkg/bridgelib` | Embeddable Go library (no separate gRPC server) |
| Debian/Ubuntu package distribution | Signed `.deb` packages, apt repository metadata, install helper, and Ubuntu install docs |
| `proto/bridge/v1` | Protobuf service definitions |
| `internal/bridge` | Session supervisor, provider adapters, event buffer |
| `internal/auth` | mTLS, JWT, and zero-trust security primitives |
| `internal/pki` | CA management, cross-signing, cert generation |

---

## 7. Security Model: Zero-Trust PKI

### 7.1 Trust Architecture

Each project (prd-manager, ndara-orchestrator, bridgectl) operates its own Certificate Authority. Trust between projects is established through cross-signing.

```
Project A CA                    Project B CA
    │                               │
    ├── Project A server cert       ├── Project B server cert
    ├── Project A client cert       ├── Project B client cert
    │                               │
    └── Cross-signs Project B CA ◄──┘
        (and vice versa)
```

### 7.2 Certificate Hierarchy

```
bridge-ca (root)
├── Bridge Server Certificate
│   └── SAN: bridge host FQDN/IP
├── Bridge Client Certificates (one per consumer)
│   ├── prd-manager client cert
│   └── ndara-orchestrator client cert
└── Cross-signed CA certificates
    ├── prd-manager CA (cross-signed by bridge CA)
    └── ndara-orchestrator CA (cross-signed by bridge CA)
```

### 7.3 Authentication Layers

**Layer 1: mTLS (Transport)**
- All gRPC connections require mutual TLS.
- Server presents a certificate signed by its project CA.
- Client presents a certificate signed by its project CA.
- Both sides verify against the cross-signed trust bundle.
- No `InsecureSkipVerify` anywhere.
- Minimum TLS 1.3.

**Layer 2: JWT (Application)**
- Every RPC call includes a short-lived JWT in gRPC metadata (`authorization: Bearer <token>`).
- JWTs are signed with Ed25519 keys (not HS256 shared secrets).
- Claims include: `sub` (caller identity), `project_id`, `aud` (bridge), `iat`, `exp`.
- TTL: 5 minutes maximum.
- Bridge verifies signature, expiry, audience, and issuer.

**Layer 3: Authorization (Policy)**
- Per-session authorization: caller must have `project_id` claim matching the session's project.
- `repo_path` validation: must be under a configured allowed-paths list.
- Per-project and global session limits enforced.
- Provider capability checks before session start.

### 7.4 Key Management

- Ed25519 keypairs for JWT signing (one per consumer project).
- RSA 4096 or ECDSA P-384 for TLS certificates.
- CA keys stored encrypted at rest (passphrase-protected PEM).
- Certificate rotation: certs expire after 90 days; automated renewal via `bridge-ca renew`.
- Revocation: CRL distribution point served by bridge daemon.

#### Step CA server changes

When `server init` changes the Step CA URL or root, the next `server start` must obtain a server certificate from the newly configured CA before listening. A valid certificate from the former CA must not be reused. Existing local client and JWT credentials remain valid. If issuance fails, startup fails and the previous certificate and trust bundle remain available for rollback. A password-based provisioner prompts during foreground startup when no password file is configured.

Acceptance criteria:

- A changed Step CA URL triggers issuance even when the requested SANs and root are unchanged.
- A changed root triggers issuance for existing installations that have no saved Step CA URL metadata.
- A failed CA switch does not replace the existing certificate or trust bundle.
- Unchanged Step CA settings reuse a fresh certificate without asking for a provisioner password.

#### Step CA outage with Bridge control

Bridge-managed operation (outbound WSS control) does not depend on Step CA. When Step CA cannot issue the managed server certificate at startup and the Bridge control client is active, the daemon starts anyway without its direct TCP listener instead of failing. Bridge control and same-machine commands keep working, and the direct listener comes back once Step CA recovers. Without active Bridge control, a Step CA failure still fails startup as before.

Acceptance criteria:

- With an active control client, a Step CA failure at startup leaves the daemon running in local (unix socket) mode, and local discovery files point at the socket. This covers both a managed certificate and an explicit TLS certificate that Step CA renews in place.
- The first Step CA attempt at startup is bounded (4 seconds) when the daemon can fall back, so a stalled CA cannot keep the local socket from appearing within the CLI's auto-start wait. A slow but healthy CA recovers through the background retry. That attempt never prompts for a provisioner password: without a password file it fails fast and the daemon degrades (the standalone path still prompts).
- Context-bound Step CA requests work on machines with a default Step client identity (`~/.step/config/identity.json`).
- The fallback serves an unauthenticated unix socket, so it is only used when the state directory is owner-only (0700, as bridgectl creates it); otherwise Step CA failures still stop startup. The fallback socket is also owner-only (0600) regardless of umask.
- The daemon records the degraded state in `direct-listener-status.json` (mode 0600) under the state directory, including the configured listen address, the failure reason, and whether a background retry is running.
- The daemon retries Step CA issuance in the background, every minute by default. On success it starts the direct listener with the configured TLS/mTLS and JWT settings, records `active`, and keeps the recovered certificate renewed. Local discovery stays on the unix socket until the next restart.
- Background retries never prompt and always continue. mTLS renewal of an existing certificate needs no provisioner password and recovers without one. When JWK issuance fails only because no password file is configured, the status records the required action (set `step_ca.provisioner_password_file`, then restart), and `doctor` shows it instead of advising a plain restart.
- Background retries are bounded by a per-attempt timeout and by daemon shutdown, including renewals of an existing certificate.
- The active status records the address actually bound.
- At the default WARN log level, the daemon logs both the degraded start and the recovery. The recovery line includes the new certificate's expiry. Retry log lines do not claim to run "before startup".
- `bridgectl doctor` reports a degraded direct listener as a warning and a recovered one as healthy. A normally started daemon leaves no status file, and `doctor` prints no direct-listener line. A status file left by a daemon that is no longer running is reported as stale, not as current health.
- Stop and a normal startup remove the status file.
- Without an active control client, a Step CA failure still fails startup.
- `bridgectl login` warns on stderr when the daemon config has a `step_ca` block, explaining that Bridge does not need Step CA, that Step CA only serves the direct listener, and how to remove it.

#### Startup Client Registry

When a bridge server is configured for Step CA-backed remote access, operators may declare known client issuers in the YAML config so the server attempts to trust their JWT public keys during startup.

Acceptance criteria:

- `step_ca.clients` entries identify a JWT `issuer` and an optional `key_path` for that issuer's Ed25519 public key.
- If `key_path` is omitted, the server checks `certs/jwt-clients/<issuer>.pub` under the bridge state directory.
- Optional client public keys that are missing, unreadable, or invalid are logged and skipped so servers can start before every client has enrolled.
- Entries marked `required: true` fail startup if their public key is missing or invalid.
- Startup-loaded client keys are added to the same JWT verifier used by normal RPC authentication.
- Step CA certificate trust does not replace JWT trust; every configured client still needs a bridge JWT public key.

### 7.5 Defense in Depth

- Bridge binds to configurable interface (default: private/localhost).
- Rate limiting on session creation and command input.
- Input size limits (max command text size).
- Secret redaction in event streams and logs.
- Audit logging of all authentication and authorization decisions.
- No plaintext traffic under any configuration.

---

## 7.6 Debian/Ubuntu Distribution

The bridge must be installable on supported Ubuntu hosts through a signed apt repository so operators can install and upgrade it with standard package-management workflows instead of building from source.

### Packaging Scope

- Ship a Debian package named `bridgectl`.
- Initial supported targets:
  - Ubuntu `24.04` (`noble`) on `amd64`
  - Ubuntu `25.04` (`plucky`) on `amd64`
- Install package contents to conventional system locations:
  - `bridgectl` and `bridge-ca` binaries in `/usr/bin`
  - default config in `/etc/bridgectl/bridge.yaml`
  - systemd user unit in `/usr/lib/systemd/user/bridgectl.service`, with `bridge.service` as a compatibility alias
- On a fresh install, the post-install script prints instructions for `systemctl --user enable --now bridgectl`. On upgrade, it must explain that apt does not restart an already-running user service, tell the user to finish active sessions, and show how to restart the active user unit without enabling both names.
- No system user or group is created; the bridge runs as the login user.
- Provide a default packaged config that allows the server to start on a fresh host without bundled provider CLIs or API keys.
- Provider CLIs and their API credentials remain operator-managed prerequisites and must be documented separately from the package install flow.
- Provider CLIs that are expected to use native self-updaters must be installed into a user-owned runtime directory. The packaged helper defaults to `$XDG_DATA_HOME/bridgectl/providers`, or `$HOME/.local/share/bridgectl/providers` when `XDG_DATA_HOME` is unset.
- `/opt/bridgectl` is reserved for explicit root-controlled provider runtimes. Native provider self-updaters must not target this directory unless they run through a controlled privileged updater.
- `runtime.provider_root` accepts absolute paths after environment expansion for `$HOME`, `${HOME}`, `$XDG_DATA_HOME`, and `${XDG_DATA_HOME}` so per-user provider roots can be documented without hard-coding a login name.

### Publishing and Hosting

- Release automation must build `.deb` artifacts from release tags using the existing release workflow pattern.
- The apt repository must be published in a GitHub-hosted location with the full Debian repository structure (`dists/`, `pool/`, `Packages`, `Release`, `InRelease`).
- Repository metadata and packages must be signed with a GPG key stored in GitHub Actions secrets.
- Release artifacts must also be attached to the GitHub release for direct inspection/download.

### Installation Flow

- Provide an `install.sh` helper that:
  - installs the repository signing key into `/etc/apt/keyrings`
  - writes the apt source list entry
  - runs `apt-get update`
  - installs `bridgectl`
- Installation documentation must include both the helper-script path and the equivalent manual apt commands.

### Acceptance Criteria

- A release tag builds a signed `.deb` for each supported Ubuntu target.
- The published apt repository is consumable with standard `apt` commands on supported Ubuntu releases.
- A clean Ubuntu host can install `bridgectl`, start the systemd service, and pass a basic daemon health check.
- Local session auto-start uses an enabled `bridgectl.service` or `bridge.service` user unit when the systemd user manager is available, so provider credentials and configuration from that unit reach the server. An isolated `BRIDGECTL_STATE_DIR` or host without a user manager still starts directly. A direct server found alongside an enabled user unit is reported as a conflict instead of silently handling sessions.
- Local commands wait up to 10 seconds for a live but slow server to answer the health probe. If a recorded secure server still does not answer, session start reports a timeout and possible overload; only other probe failures point at credentials, and those include the underlying error.
- A clean Ubuntu container can run the packaged provider runtime installer as a non-root login user and install provider CLIs into the user-owned runtime directory without mutating `/opt/bridgectl`.
- During `bridgectl update`, a per-state-directory maintenance lease blocks new session launches from the preflight check through restart and health verification. The session safeguard includes launches still running setup. Without `--force`, an unhealthy server or any active/in-flight session aborts before package changes; with `--force`, update can restart an unhealthy server only through the service verified to own its PID.
- `bridgectl update` probes and lists sessions successfully in local, TLS-only, and mutual-TLS modes. It restarts only the service that owns the server process; unmanaged servers are not restarted with guessed configuration. Installation documentation explains the canonical `bridgectl.service` user unit and its old `bridge.service` alias.
- `bridgectl update` recognizes a Homebrew install from the binary's Caskroom path and reports a failed `brew` probe as that failure, not as an unmanaged binary. A Homebrew upgrade keeps the launch agent plist and its settings, although the cask's uninstall step deletes the file.
- `bridgectl doctor` and `config.ValidateNodeRuntime` treat the `.nvmrc` Node major as a minimum, consistent with `package.json` `"engines": {"node": ">=24"}`: a newer major on `PATH` passes, an older one is reported (#305).
- The release workflow includes smoke coverage that validates apt installation in containers and on an EC2 host.
- `README.md` and `docs/` describe package installation, runtime prerequisites, and service behavior accurately.

## 7.7 External Deployment Profiles

The bridge package is deployment-neutral. Consumer platforms are responsible for authoring their own systemd drop-ins, credential injection, provisioning guides, and readiness checks. The package ships `bridge-example.yaml` as a reference config; all deployment-specific orchestration lives outside this repository.

## 7.8 Published Container Runtime

The published container image must support an environment-only startup path for
operators that already provide an external container or VM isolation boundary.
The image is responsible for making its bundled provider CLIs discoverable and
for starting the bridge with a container-appropriate default configuration when
no command-line arguments are supplied.

### Container Startup Contract

- Running the image with no command arguments starts `bridgectl server start`
  using the bundled Docker configuration.
- `BRIDGE_CONFIG` remains the override for operators that want to mount or
  generate a custom bridge configuration.
- When Docker command arguments are supplied, the entrypoint performs normal
  runtime initialization and then executes those arguments as the non-root
  `bridge` user.
- The bundled `codex`, `claude`, `opencode`, and `gemini` CLIs are exposed on
  `PATH` inside the image.
- Provider authentication may be supplied through environment variables or
  provider-native credential files. Codex accepts `OPENAI_API_KEY`,
  `CODEX_API_KEY`, `CODEX_AUTH`, `CODEX_HOME/auth.json`, or the default
  `~/.codex/auth.json`.
- Codex account-token expiry should surface as an actionable operator error
  that points to refreshing the desktop's `auth.json` instead of exposing only
  the provider's raw token expiry payload.

### Codex Desktop Authentication Lifecycle

- CA-1: Prefer an existing valid account `auth.json` in explicit `CODEX_HOME`,
  or `~/.codex` then `~/.config/bridgectl/codex-home` when no home is specified.
  Explicit homes isolate sessions and never fall back to another home.
  Home discovery uses the effective session's `HOME`, or `USERPROFILE` on
  Windows, without borrowing a daemon account absent from that environment.
- CA-2: Bootstrap missing account credentials from valid `CODEX_AUTH` JSON into
  explicit `CODEX_HOME` or the managed home. Each desktop owns its mutable copy;
  subsequent sessions and daemon restarts preserve credentials refreshed by Codex.
- CA-3: With no account or valid seed, use `CODEX_API_KEY`, then
  `OPENAI_API_KEY`, then an existing API-key auth file. Materialize environment
  API keys in native `auth.json`. Account sessions suppress API-key environment
  overrides. Malformed/empty credential files and seeds do not pass health alone.
- CA-4: Health checks use the actual session environment, including its home,
  and match command preparation. Credential contents never appear in errors.
  Health checks select and validate readable credential sources without writing;
  command preparation validates bootstrap directory creation and atomic writes
  and must report failures before launching the provider.
  Startup probes use the same selected credentials. Fallback selects local
  credential sources; a server-rejected account is reported to the operator,
  never retried with billable API credentials or replayed automatically.
- CA-5: Operators rotate credentials explicitly: stop the daemon and its
  sessions, replace its environment, remove the selected home's `auth.json`,
  then restart. No fingerprint files are required. Clear native and managed
  auth files when replacing all default-home sources. Other Codex state stays.
  This interrupts existing sessions; new sessions use the replacement seed.

### Provider-Scoped Unprotected Mode

Provider sessions remain protected by default. Operators may opt a provider into
its native permissive mode by setting the provider-specific bridge environment
variable to a boolean true value:

| Provider | Environment variable | Provider behavior |
|---|---|---|
| `codex` | `BRIDGE_CODEX_UNPROTECTED` | Adds `--dangerously-bypass-approvals-and-sandbox`. |
| `claude` | `BRIDGE_CLAUDE_UNPROTECTED` | Adds `--dangerously-skip-permissions`. |
| `opencode` | `BRIDGE_OPENCODE_UNPROTECTED` | Adds `--auto`. |
| `gemini` | `BRIDGE_GEMINI_UNPROTECTED` | Adds `--yolo`. |

Boolean parsing follows Go boolean syntax. Invalid values fail closed with a
clear provider startup error. The provider-specific setting applies to both
startup probes and launched sessions so health checks reflect the runtime mode
that user sessions will use.

### Acceptance Criteria

- A container can start the bridge with only runtime environment variables and
  no mounted provider YAML.
- `codex`, `claude`, `opencode`, and `gemini` are available on `PATH` in the
  published-style image.
- Docker command arguments are honored after entrypoint initialization.
- The remote Step CA E2E client enrolls using the JWK provisioner created by
  the test CA and connects using a DNS name in the server certificate. The SDK
  test fixture uses that CA's root as its trust bundle.
  `make test-remote-stepca` reports success only when setup and
  the client succeed; build, startup, wait, and client failures return nonzero
  after Compose cleanup, including when the client has already exited.
- Provider unprotected mode is opt-in, provider-scoped, defaults to protected
  behavior, and fails closed on invalid boolean values.
- Manual Docker e2e coverage starts a published-style bridge container and uses
  the Go SDK from a separate test-client container to verify:
  - Codex protected mode does not write a marker under a disposable repo's
    `.git` directory.
  - Codex unprotected mode writes the marker under `.git`.
  - Claude protected mode does not write a marker under `.git`.
  - Claude unprotected mode writes the marker under `.git`.

---

## 8. gRPC API Contract (v1)

### 8.1 Service Definition

```protobuf
syntax = "proto3";
package bridge.v1;

service BridgeService {
  // Session lifecycle
  rpc StartSession(StartSessionRequest) returns (StartSessionResponse);
  rpc StopSession(StopSessionRequest) returns (StopSessionResponse);
  rpc GetSession(GetSessionRequest) returns (GetSessionResponse);
  rpc ListSessions(ListSessionsRequest) returns (ListSessionsResponse);

  // Command routing
  rpc SendInput(SendInputRequest) returns (SendInputResponse);

  // Event streaming
  rpc StreamEvents(StreamEventsRequest) returns (stream SessionEvent);

  // Writer handoff (multi-observer model)
  rpc ClaimWriter(ClaimWriterRequest) returns (ClaimWriterResponse);
  rpc ReleaseWriter(ReleaseWriterRequest) returns (ReleaseWriterResponse);

  // Health
  rpc Health(HealthRequest) returns (HealthResponse);

  // Provider discovery
  rpc ListProviders(ListProvidersRequest) returns (ListProvidersResponse);
}
```

### 8.2 Session Lifecycle

**StartSession**
```
Request:
  project_id: string (required)
  session_id: string (required, caller-generated UUID)
  repo_path: string (required, absolute path on bridge host)
  provider: string (required: "codex" | "claude" | "opencode")
  agent_opts: map<string, string> (optional, provider-specific)

Response:
  session_id: string
  status: SessionStatus (STARTING | RUNNING | FAILED)
  created_at: google.protobuf.Timestamp
```

**StopSession**
```
Request:
  session_id: string (required)
  force: bool (optional, skip graceful shutdown)

Response:
  status: SessionStatus (STOPPING | STOPPED)
```

**GetSession**
```
Request:
  session_id: string

Response:
  session_id: string
  project_id: string
  provider: string
  status: SessionStatus
  created_at: google.protobuf.Timestamp
  stopped_at: google.protobuf.Timestamp (if applicable)
  error: string (if FAILED)
```

### 8.3 Command Routing

**SendInput**
```
Request:
  session_id: string (required)
  text: string (required, max 64KB)
  idempotency_key: string (optional)

Response:
  accepted: bool
  seq: uint64 (assigned sequence number)
```

### 8.4 Event Streaming

**StreamEvents**
```
Request:
  session_id: string (required)
  after_seq: uint64 (optional, resume from sequence)

Response (stream):
  SessionEvent:
    seq: uint64
    timestamp: google.protobuf.Timestamp
    session_id: string
    project_id: string
    provider: string
    type: EventType
    stream: string ("system" | "stdout" | "stderr")
    text: string
    done: bool
    error: string
```

**EventType enum:**
- `SESSION_STARTED`
- `SESSION_STOPPED`
- `SESSION_FAILED`
- `STDOUT`
- `STDERR`
- `INPUT_RECEIVED`
- `BUFFER_OVERFLOW`

### 8.5 Health

**Health**
```
Request: (empty)

Response:
  status: string ("serving" | "not_serving")
  providers: repeated ProviderHealth
    provider: string
    available: bool
    error: string        // reason if unavailable: missing credential, binary not found, probe failure, etc.
```

Provider availability reflects binary presence, credential availability, and daemon-startup probe results:

| Condition | `available` | `error` |
|---|---|---|
| Binary found, all required env vars set | `true` | `""` |
| Binary found, required env var missing | `false` | `"required env var CLAUDE_CODE_OAUTH_TOKEN not set"` |
| Binary not found or not executable | `false` | `"binary not found: claude"` |
| Startup probe timed out or failed (daemon only) | `false` | `"startup probe failed: ..."` |

Startup probe failures are recorded on the provider at daemon boot via `SetUnavailable` and returned by every subsequent `Health()` call until the daemon restarts. The local server (`bridgectl`) does not run startup probes, so this condition applies to the daemon only.

The daemon `status` field reflects overall daemon health, not aggregate provider health. A daemon with zero available providers still returns `"serving"` — callers must inspect per-provider entries to determine which providers can accept sessions.

---

## 9. Provider Adapter Contract

### 9.1 Interface

```go
type Provider interface {
    ID() string
    Start(ctx context.Context, cfg SessionConfig) (SessionHandle, error)
    Send(handle SessionHandle, text string) error
    Stop(handle SessionHandle) error
    Events(handle SessionHandle) <-chan Event
    Health(ctx context.Context) error
}

type SessionConfig struct {
    ProjectID  string
    SessionID  string
    RepoPath   string
    Options    map[string]string
}

type SessionHandle interface {
    ID() string
    PID() int
}
```

### 9.2 Providers at Launch

| Provider | Binary | Communication | Notes |
|---|---|---|---|
| `codex` | `codex` | stdio (stdin/stdout/stderr) | OpenAI Codex CLI |
| `claude` | `claude` | stdio (stdin/stdout/stderr) | Anthropic Claude CLI |
| `opencode` | `opencode` | stdio (stdin/stdout/stderr) | OpenCode CLI |

Each adapter:
- Spawns the provider binary as a child process.
- Pipes stdin for input, reads stdout/stderr for events.
- Monitors process health (PID alive check).
- Handles graceful shutdown (SIGTERM, then SIGKILL after timeout).
- Reports provider availability via `Health()`.

### 9.3 Provider Binary Resolution

`bridgectl update agents` and `install-provider-runtime` install provider CLIs
into a user-owned runtime directory. The server must launch those CLIs without
extra configuration, so a host's managed runtime is not silently ignored in
favor of whatever happens to be on `PATH` (or nothing, when the daemon inherited
a stale `PATH`).

- The provider runtime directory is `runtime.provider_root` when set, otherwise
  `$XDG_DATA_HOME/bridgectl/providers`, or `~/.local/share/bridgectl/providers`
  when `XDG_DATA_HOME` is unset. `bridgectl update agents` and the server use
  the same default.
- At server startup, a provider whose `binary` is a bare command name (built-in
  auto-detected providers and config providers alike) resolves to
  `<runtime dir>/node_modules/.bin/<binary>` when that file exists, is
  executable, and either answers `--version` successfully or, when `PATH` has
  no copy, is still running when the 3-second probe timeout kills it. The server then launches that
  absolute path for health checks and sessions.
- Probes run in parallel, use the credential-free version-probe environment,
  keep at most 4 KiB of output, and run in their own process group that is
  killed once the probe finishes, so a hanging, noisy, or forking launcher can
  neither push startup past the 5-second auto-start deadline, grow daemon
  memory, nor leave processes behind.
- Runtime probes and the first Step CA attempt share one 4.5-second startup
  budget: the Step CA attempt gets what the probes leave, but never less than
  500 ms, so slow probes plus a stalled CA still open the local socket inside
  the 5-second auto-start wait. The deferred direct listener retries Step CA
  after startup.
- Runtime resolution applies to macOS and Linux. Windows keeps resolving
  providers on `PATH`: it cannot run PTY provider sessions, and its `.cmd`
  launchers are not handled by provider health and launch paths.
- When the runtime copy is missing, the server uses `PATH` as before. When it
  is present but fails its `--version` probe (for example an npm package whose
  postinstall never ran), the server logs a warning naming the runtime path and
  falls back to `PATH`, so a broken runtime never removes a provider that works
  from `PATH`.
- A runtime copy that times out is unverified: a cold start on a loaded machine
  (for example at login, when the launch agent starts) can make a working copy
  slow, but can also hide a broken one. The server logs a warning and uses the
  `PATH` copy when there is one. Otherwise it still uses the runtime copy, so a
  slow start never hides a provider until the next restart. A probe
  stopped because its caller cancelled is treated as a failure.
- The launcher's own exit status decides the probe: a launcher that exits 0 is
  accepted even if a descendant keeps its output open, and one that exits
  non-zero is a failure even if a descendant holds its output past the
  timeout. Only a launcher still running at the deadline counts as slow.
- Absolute and relative (`./…`) binaries keep their existing behavior.
- Resolution happens once per server start; updating the runtime still requires
  a daemon restart, as `update agents` already documents.
- `bridgectl provider list` without a running server uses the same resolution.
- `bridgectl update agents` allows the Claude Code postinstall whenever Claude is
  being installed or is already in the runtime, because every update reinstalls
  the whole runtime. It runs the reinstalled Claude's `--version`, with a time
  limit, before replacing the live runtime, so an install without its native
  binary is rejected.

Acceptance criteria:

- With `codex` installed only in the default runtime directory and absent from
  `PATH`, the server registers `codex`, `codex-app-server`, `codex-edit`, and
  `codex-review`, and launches the runtime binary.
- A runtime binary that fails `--version` is skipped with a warning, and the
  same provider still registers from `PATH` when it is there.
- A configured `runtime.provider_root` takes precedence over the default
  directory.
- A runtime binary that hangs on `--version` does not delay startup past the
  auto-start deadline. The server logs that it was slow and launches the `PATH`
  copy, or the runtime copy when `PATH` has none.

---

## 10. Event Model

### 10.1 Event Envelope

```go
type Event struct {
    Seq       uint64    // monotonic per session
    Timestamp time.Time
    ProjectID string
    SessionID string
    Provider  string
    Type      EventType
    Stream    string    // "system", "stdout", "stderr"
    Text      string
    Done      bool
    Error     string
}
```

### 10.2 Ring Buffer

- Bounded ring buffer per session (default: 10,000 events).
- When buffer is full, oldest events are dropped and a `BUFFER_OVERFLOW` event is emitted.
- `StreamEvents` with `after_seq` replays from buffer, then switches to live streaming.
- Buffer is released when session is removed (after stop + configurable retention period).

### 10.3 Durable SDK Replay Requirement

- The bridge must maintain a per-session outbound event queue that continues to enqueue agent events even when no SDK stream is connected.
- Delivery semantics are at-least-once per `(project_id, session_id, subscriber_id)`.
- The SDK must identify itself with a stable `subscriber_id` and resume using last acknowledged sequence.
- On reconnect, the bridge replays all queued events with `seq > ack_seq` in order, then switches to live tailing.
- If queued events exceed retention capacity, bridge emits `BUFFER_OVERFLOW` and resumes from the earliest retained sequence.
- Scope: guaranteed replay is required while the bridge daemon remains running and session is active; restart durability remains out of scope for this phase.

---

## 11. Go SDK (`bridgeclient`)

### 11.1 Package Structure

```
pkg/bridgeclient/
├── client.go          // Main client type
├── options.go         // Client configuration
├── session.go         // Session operations
├── events.go          // Event subscription
├── auth.go            // mTLS + JWT credential setup
└── errors.go          // Typed errors
```

### 11.2 Client API

```go
// Create a client with zero-trust credentials
client, err := bridgeclient.New(
    bridgeclient.WithTarget("bridge.example.com:9445"),
    bridgeclient.WithMTLS(bridgeclient.MTLSConfig{
        CACertPath: "certs/ca-bundle.crt",  // includes cross-signed CAs
        CertPath:   "certs/client.crt",
        KeyPath:    "certs/client.key",
    }),
    bridgeclient.WithJWT(bridgeclient.JWTConfig{
        PrivateKeyPath: "certs/jwt-signing.key",
        Issuer:         "prd-manager",
        Audience:       "bridge",
    }),
)

// Start a session
resp, err := client.StartSession(ctx, &bridge.StartSessionRequest{
    ProjectId: "my-project",
    SessionId: uuid.NewString(),
    RepoPath:  "/repos/my-project",
    Provider:  "claude",
})

// Send input
_, err = client.SendInput(ctx, &bridge.SendInputRequest{
    SessionId: sessionID,
    Text:      "review the code in main.go",
})

// Stream events (with reconnect/resume)
stream, err := client.StreamEvents(ctx, &bridge.StreamEventsRequest{
    SessionId: sessionID,
    AfterSeq:  lastSeenSeq,
})
for {
    event, err := stream.Recv()
    if err != nil { break }
    // process event
}
```

### 11.3 Built-in Resilience

- Automatic retry with exponential backoff for transient failures.
- JWT auto-renewal before expiry.
- Connection keepalive and health checking.
- Configurable timeouts per operation.
- Subscriber cursor tracking (`subscriber_id`, `ack_seq`) for reconnect + missed-event replay.

---

## 12. CLI Tool: `bridge-ca`

### 12.1 Commands

```bash
# Initialize a new CA for this project
bridge-ca init --name "bridgectl" --out certs/

# Generate server certificate for the bridge daemon
bridge-ca issue --type server --cn "bridge.example.com" \
    --san "bridge.example.com,192.168.1.10" \
    --ca certs/ca.crt --ca-key certs/ca.key \
    --out certs/bridge

# Generate client certificate for a consumer project
bridge-ca issue --type client --cn "prd-manager" \
    --ca certs/ca.crt --ca-key certs/ca.key \
    --out certs/prd-manager-client

# Cross-sign another project's CA
bridge-ca cross-sign \
    --signer-ca certs/ca.crt --signer-key certs/ca.key \
    --target-ca ../prd-manager-control-plane/certs/ca.crt \
    --out certs/prd-manager-ca-cross-signed.crt

# Build a trust bundle (own CA + all cross-signed CAs)
bridge-ca bundle \
    --ca certs/ca.crt \
    --cross-signed certs/prd-manager-ca-cross-signed.crt \
    --cross-signed certs/ndara-ca-cross-signed.crt \
    --out certs/ca-bundle.crt

# Generate Ed25519 keypair for JWT signing
bridge-ca jwt-keygen --out certs/jwt-signing

# Renew expiring certificates
bridge-ca renew --cert certs/bridge.crt --ca certs/ca.crt --ca-key certs/ca.key

# Verify a certificate chain
bridge-ca verify --cert certs/bridge.crt --bundle certs/ca-bundle.crt
```

---

## 13. Runtime/Policy Configuration

```yaml
# bridge.yaml
server:
  listen: "0.0.0.0:9445"

tls:
  ca_bundle: "certs/ca-bundle.crt"
  cert: "certs/bridge.crt"
  key: "certs/bridge.key"

auth:
  jwt_public_keys:
    - issuer: "prd-manager"
      key_path: "certs/prd-manager-jwt.pub"
    - issuer: "ndara-orchestrator"
      key_path: "certs/ndara-jwt.pub"
  jwt_audience: "bridge"
  jwt_max_ttl: "5m"

sessions:
  max_per_project: 5
  max_global: 20
  idle_timeout: "24h"
  stop_grace_period: "10s"
  event_buffer_size: 10000

input:
  max_size_bytes: 65536

providers:
  codex:
    binary: "codex"
    args: ["--quiet"]
    startup_timeout: "30s"
  claude:
    binary: "claude"
    args: ["--print", "--verbose"]
    startup_timeout: "30s"
  opencode:
    binary: "opencode"
    args: []
    startup_timeout: "30s"

allowed_paths:
  - "/home/*/repos"
  - "/opt/projects"

logging:
  level: "info"
  format: "json"
  redact_patterns:
    - "(?i)(api[_-]?key|token|secret|password)\\s*[:=]\\s*\\S+"
```

---

## 14. Integration Plans

### 14.1 prd-manager-control-plane Integration

**Current state**: `internal/agent/Manager` directly spawns agent subprocesses via `exec.CommandContext`. Events are emitted in-process via callback.

**Target state**: Replace `agent.Manager` usage in `httpapi/server.go` with `bridgeclient.Client`. The bridge client connects to a bridge daemon (local or remote) over gRPC+mTLS+JWT.

Changes required:
1. Add `pkg/bridgeclient` as a Go module dependency.
2. Add bridge configuration to server config (`bridge_target`, cert paths, JWT key path).
3. Replace `s.agentManager.Start(...)` calls with `bridgeClient.StartSession(...)`.
4. Replace `s.agentManager.Send(...)` calls with `bridgeClient.SendInput(...)`.
5. Replace `s.agentManager.Stop(...)` calls with `bridgeClient.StopSession(...)`.
6. Replace `s.agentManager.SetEventHandler(...)` with a goroutine calling `bridgeClient.StreamEvents(...)` and forwarding events to the existing `onAgentEvent` handler.
7. Add `provider` field to session-related API requests.
8. Keep existing Slack/CLI fan-out logic unchanged.

### 14.2 ndara-ai-orchestrator Integration

**Current state**: `agentd` implements the `AgentDaemon` gRPC service with stub handlers. `RunTask` logs the request but does not actually execute agent tasks. `StreamEvents` sends hardcoded demo events.

**Target state**: `agentd` uses `bridgeclient.Client` to connect to a local or remote bridge daemon. `RunTask` maps to `StartSession` + `SendInput`. `StreamEvents` maps to bridge `StreamEvents`.

Changes required:
1. Add `pkg/bridgeclient` as a Go module dependency.
2. In `agentd/main.go`, create a `bridgeclient.Client` connected to the local bridge daemon.
3. `RunTask` handler: call `bridgeClient.StartSession(...)` with the task's repo context, then `bridgeClient.SendInput(...)` with the task text.
4. `StreamEvents` handler: proxy `bridgeClient.StreamEvents(...)` to the caller, mapping bridge events to the existing `orch.v1.Event` protobuf.
5. `CancelRun` handler: call `bridgeClient.StopSession(...)`.
6. Reuse existing mTLS + JWT auth layers (the bridge has its own independent auth; `agentd` authenticates to the bridge as a separate trust boundary).

---

## 15. Success Criteria

1. Both consumer projects can start, command, and stop codex/claude/opencode sessions through the bridge.
2. Agent subprocess crashes do not affect the bridge daemon or consumer processes.
3. Event streams support reconnect/replay via sequence offsets.
4. All communication is encrypted with mTLS; all operations require valid JWTs.
5. Cross-signed CA trust enables secure communication between independently managed projects.
6. Session limits and policy guards are enforced.
7. Provider unavailability is detected and reported gracefully.
8. SDK reconnect receives all unseen queued session events in order (or explicit overflow signal if retention is exceeded).

---

## 16. Future Scope (Deferred)

- Additional providers: `gemini`, `droid`
- SDKs for Python, TypeScript (generated from protobuf)
- SPIFFE/SPIRE integration for workload identity
- Web UI for bridge status and session management
- CRL/OCSP for real-time certificate revocation
- Multi-bridge clustering and session migration
- Policy-as-code (OPA/Rego) for authorization decisions

---

## 17. Agent Telemetry Foundation

bridgectl owns a provider-neutral telemetry foundation for measuring questions
that interrupt agent sessions. Live session wiring, operator reporting, shared
aggregation, and remote storage are separate follow-up work tracked by issues
#231 and #232.

### 17.1 Acceptance Criteria

- **TEL-001 — Correlation:** A complete agent question observation is classified
  as permission, confirmation, choice, clarification, or unknown and is
  correlated only with the next complete human response for the same session.
- **TEL-002 — Stable aggregation:** Equivalent questions from the same provider
  have a stable fingerprint after ANSI removal, redaction, and canonicalization;
  volatile path and numeric values do not split aggregate statistics.
- **TEL-003 — Privacy:** Event text is redacted before it reaches any sink or is
  retained as an aggregate example. Common credential assignments and bearer
  authorization values must not remain in persisted JSON or feedback output.
- **TEL-004 — Local persistence:** The local JSONL sink writes one valid event
  per line, creates parent directories with mode `0700`, and enforces mode
  `0600` on both new and existing event files.
- **TEL-005 — Export contract:** Feedback uses schema version 1, contains only
  aggregate question statistics, and is deterministically ordered by frequency
  and fingerprint.
- **TEL-006 — Failure isolation:** Analyzer callers do not receive sink errors.
  The live integration in #231 must additionally move sink I/O off the provider
  I/O path and define flush/shutdown behavior before telemetry is enabled.

The analyzer API consumes complete logical observations. Provider-specific PTY
stream framing and redraw deduplication belong to the live integration in #231;
raw PTY chunks must not be passed through as if they were complete questions or
answers.

### 17.2 Live Question Telemetry (#231)

- **TEL-101 — Configuration:** Telemetry is disabled by default. When enabled,
  configuration controls the local spool directory, per-segment and total-disk bounds,
  queue size, inclusion of redacted example text, and default rolling report
  window. Paths support normal environment/home expansion. An optional gRPC
  collector target selects acknowledged remote delivery; plaintext transport
  requires an explicit private-network opt-in and TLS supports a custom CA and
  server name.
- **TEL-102 — Live capture:** Every provider session records lifecycle events,
  frames arbitrary output/input chunks into logical observations, deduplicates
  terminal redraws, and correlates only writer-authorized human input.
- **TEL-103 — Session isolation:** Telemetry errors and a full/slow sink cannot
  fail or delay provider output, input, session creation, or session shutdown.
  Queued events are flushed inside a bounded shutdown deadline.
- **TEL-104 — Reporting:** `bridgectl telemetry report` reads local JSONL and
  reports the selected rolling window, session and agent-hour question rates,
  accepted/rejected/changed/unknown rates, median answer latency, and top stable
  fingerprints.
- **TEL-105 — Export:** `bridgectl telemetry export --format json` emits the
  schema-version-1 aggregate defined by the telemetry foundation. It contains
  no unredacted transcript or credential values.
- **TEL-106 — Provider evidence:** Claude and Codex prompt fixtures cover
  provider-shaped permission/question output, including fragmented ANSI output.
- **TEL-107 — Docker proof:** A Docker Compose e2e starts the real bridge and a
  separate collector, runs a deterministic provider question/answer session,
  and verifies the collector-owned volume from a client container.
- **TEL-108 — Event filtering:** Operators may configure an allow-list of
  telemetry event kinds. Supported values are `session_started`, `question`,
  `answer`, and `session_ended`; unknown, duplicate, or blank entries fail fast.
  Filtering happens before persistence or network delivery.
- **TEL-109 — Collector:** An optional gRPC collector accepts bounded JSONL
  segments, exposes standard gRPC health, and durably writes private segments
  to a mounted volume before acknowledging them. The bridge delivers through
  its bounded asynchronous capture queue and durable spool, so collector
  latency or failure cannot block session I/O. The standalone Compose
  deployment publishes the collector only on loopback.
- **TEL-110 — Bounded storage:** The shared JSONL spool seals immutable segments
  before a configured per-segment byte limit and evicts the oldest immutable
  segments when total spool usage exceeds a configured disk-byte budget.
  Reports and exports read retained segments oldest-first. Both bridge-local
  and collector-local spools default to a 1 GB disk budget without requiring
  an external log-management service. The bridge defaults to a 10-second flush
  interval. Configuration uses the human-readable `max_disk_space` setting and
  never derives capacity from a segment-count limit.
- **TEL-111 — Durable streaming:** Remote delivery uses a long-lived
  bidirectional gRPC stream. The bridge first stores redacted events in a
  bounded segmented JSONL outbox, retries unacknowledged segments with stable
  identifiers, and removes a segment only after the collector acknowledges a
  durable write. Collector outages never block provider session I/O; when the
  outbox limit is exhausted, the oldest segment is evicted with an observable
  warning.
- **TEL-112 — Shared collector spool:** The collector durably accepts each
  segment into the same bounded segmented JSONL store used for volume
  retention. Duplicate segment identifiers are idempotently acknowledged. In
  S3 mode, completed segments remain in the collector spool until an immutable
  object upload succeeds; S3 outages therefore do not move backpressure onto
  bridge sessions.
- **TEL-113 — S3 proof:** The collector can upload bounded JSONL segments to an
  operator-created S3 bucket using the standard AWS credential chain, region,
  and an optional key prefix. An opt-in end-to-end test creates a unique prefix,
  streams question and answer events through the real gRPC collector, verifies
  the resulting object through S3, and deletes only objects created under that
  prefix. The test never creates or deletes the bucket.
- **TEL-114 — Full interaction corpus:** Operators may explicitly retain the
  complete bidirectional interaction stream with `provider_output` and
  `user_input`, or select every supported kind with `all`. The default remains
  lifecycle plus derived question/answer events so upgrades do not silently
  begin retaining transcripts. Full-stream events preserve source chunk order,
  direction, provider stream type, byte counts, and per-session monotonic
  sequence numbers. Provider output includes both normal and thinking streams;
  human input is observed only after active-writer authorization. Content is
  stripped of terminal controls and redacted before it reaches the async queue,
  durable bridge spool, gRPC transport, collector volume, or S3. Invalid UTF-8
  is represented only by metadata rather than forwarded as opaque content.
  Full-capture interaction records have a separate 1-MiB safety bound from the
  semantic question framer; oversized records carry explicit omission metadata.
  Malformed records do not cause later valid records to be discarded.
  Derived question/answer events remain available alongside the stream so
  analytics and corpus reconstruction do not compete for one representation.
- **TEL-115 — Composite session identity:** Every newly captured event carries
  a stable bridge `source_id` in addition to its existing `session_id`.
  Correlation, framing, sequencing, and reporting key sessions by the composite
  `(source_id, session_id)` identity so independent bridge instances cannot
  conflate equal session IDs. An explicit `telemetry.source_id` is supported;
  when omitted, bridgectl generates a UUID once and persists it with mode
  `0600` under the bridge telemetry state directory. Existing schema-version-1
  events without `source_id` remain readable as legacy-source events.
- **TEL-116 — Versioned session context:** Newly captured telemetry uses schema
  version 2 and emits one `session_context` record per session. The record may
  include an explicit opaque actor ID and source label, OS/architecture, a
  stable private machine ID, privacy-safe working-directory ID, and best-effort
  Git branch, commit, and keyed repository metadata.
  Raw absolute paths, repository URLs, remote hosts, credentials, hostnames,
  Git author identities, and environment values are never persisted as context. Version-1
  records remain readable and valid only under their legacy contract.
- **TEL-117 — Private longitudinal identifiers:** Repository and working
  directory identifiers are HMAC-SHA256 values generated with a private
  32-byte identity key. The key is loaded from an operator-selected file or
  generated once beneath the telemetry state directory with mode `0600`.
  Canonical Git remotes have credentials, query strings, and fragments removed
  before hashing. Explicit actor IDs and source labels use the bounded source-ID
  character contract and remain optional pending authenticated attribution.
- **TEL-118 — Incremental interaction analysis:** A provider-neutral analyzer
  consumes events incrementally, deduplicates and orders them by composite
  session identity and sequence, coalesces adjacent compatible stream events
  into turns, and reports duplicates, gaps, out-of-order data, legacy records,
  omitted content, and redactions. Thinking streams remain distinct from normal
  output and are excluded from example LLM evidence by default. Sequence gaps
  end contiguous turns; new lifecycle starts reset sequence tracking for reused
  identities. Turn text is emitted in UTF-8-safe chunks of at most 64 KiB with
  explicit continuation metadata, while metrics count logical turns.
- **TEL-119 — Analysis integration examples:** The repository contains a
  non-production example that derives deterministic collaboration metrics and
  evidence-backed findings, exposes read-only HTTP endpoints, and constructs a
  bounded redacted packet for an optional external model without making a model
  API call. Production authentication, analysis orchestration, UI, and warehouse
  storage remain outside bridgectl.
