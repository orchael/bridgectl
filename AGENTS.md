# Repository Guidelines

## Project Structure & Module Organization
Core binaries live in `cmd/`: `cmd/bridge` (daemon) and `cmd/bridge-ca` (certificate tooling). Service contracts are in `proto/bridge/v1`, with generated Go stubs in `gen/bridge/v1` (regenerate, do not hand-edit). Runtime internals are organized under `internal/` by domain: `auth`, `bridge`, `config`, `pki`, `provider`, and `server`. Public SDK code is in `pkg/bridgeclient`. Supporting artifacts live in `config/`, `scripts/`, `certs/`, and integration scenarios in `e2e/`.

## Build, Test, and Development Commands
- `make setup`: Run at the start of every session (agent sessions included). Persists the Go tools directory on `PATH` and installs/registers the `pre-commit` and `pre-push` git hooks from `.pre-commit-config.yaml`, so local checks (`gofmt`, `goimports`, `golangci-lint`, `go test -race`) actually run before a commit or push instead of only in CI.
- `make build`: Generates protobuf stubs, then builds `bin/bridgectl` and `bin/bridge-ca`.
- `make proto`: Regenerates Go code from `proto/bridge/v1/bridge.proto`.
- `make test`: Runs all Go tests with race detection in a private, non-root Docker container. The wrapper copies only tracked source into its image, supplies no host mounts or credentials, and refuses a host with a bridgectl server marker or insufficient memory. CI runs on a disposable hosted runner.
- `make test-cover`: Produces `coverage.out` and `coverage.html`.
- `make lint`: Runs `golangci-lint` across the module.
- `make fmt`: Applies `gofmt -s -w .` and `goimports -w .`.
- `make dev-setup`: Builds binaries and generates development certificates.

## Coding Style & Naming Conventions
Use standard Go formatting and imports (`make fmt` before commits). Keep packages focused and lower-case; exported identifiers use `CamelCase`, unexported use `camelCase`. Prefer descriptive file names aligned to domain behavior (for example, `supervisor.go`, `interceptors.go`). Never hand-edit files under `gen/`; they are generated from `proto/`. To update them, edit the relevant `.proto` file and run `make proto`, then commit the resulting changes in `gen/` together with the proto change.

## Testing Guidelines
Write table-driven unit tests beside implementation files with `_test.go` suffix (for example, `internal/bridge/eventbuf_test.go`). Favor deterministic tests and include race-safe behavior checks for concurrent code paths. Run `make test` on a disposable local machine before opening a PR, or use its hosted CI job when a live daemon or insufficient memory makes local execution unsafe; use `make test-cover` when changing critical auth, session, or provider flows.

Never run `go test -race`, the full suite, or integration tests directly on a host that serves live bridgectl sessions. Use `make test`, `make test-cover`, or `make test-cli-e2e`; they run in the private test container. If the wrapper refuses because Docker or memory isolation cannot be proved, leave the live daemon untouched and use the disposable GitHub CI job for the full gate. Legacy Compose E2E targets require a disposable hosted runner. Check `bridgectl server status` and `bridgectl session list` before and after local isolated tests to record session continuity.

## Commit & Pull Request Guidelines
History follows concise, imperative subjects (for example, `Add gRPC server...`, `Fix data races...`). Keep commits scoped to a single logical change. When a proto change regenerates files under `gen/`, always include those regenerated files in the same commit as the `.proto` change — never leave them as unstaged modifications. PRs should include:
- A short problem/solution summary.
- Linked issue or task reference when available.
- Test evidence (`make test`, and e2e notes when relevant).
- Config or operational impact (ports, certs, auth behavior).

## Security & Configuration Tips
Treat `config/bridge.yaml` as local-dev plaintext mode only. For realistic environments, use `config/bridge-dev.yaml` with mTLS and JWT keys from `certs/`. Never commit private keys, tokens, or environment-specific secrets.

## Debugging High CPU / Performance Issues

Full walkthrough with a worked example: `docs/docs/guides/debugging-high-cpu.md`. Quick reference for this repo specifically:

1. **Never experiment against an installed/production bridgectl service.** It may be serving real sessions. Build this repo's binary (`make build-cli`) and run it with isolated state (`make dev-server-start`, `make dev-session-codex`/`dev-session-claude` with `DEV_REPO=...`) — see "Developing bridgectl when bridgectl is already installed" in `README.md`.
2. **Distinguish threads from processes before theorizing about "multiple servers."** `htop`'s thread view shows one process's OS threads as separate rows with the same command line. Confirm with `ps -eLf | grep "server start"` — same `PID` (not the `LWP` column) means one process.
3. **pprof is opt-in and off by default.** Set `BRIDGECTL_PPROF_ADDR=127.0.0.1:<port>` before `server start` to expose `/debug/pprof/*` on loopback (see `startDebugPprof` in `cmd/bridgectl/server.go`). `make dev-server-start` always sets this; use `make dev-server-cpu-profile` / `make dev-server-goroutines`.
4. **Read the goroutine dump before the CPU profile.** If every goroutine is blocked in a recognizable wait (netpoll, `syscall.Read`, a ticker's `select`), there's no stuck/spinning goroutine — CPU is going into real work when data arrives, so go straight to the CPU profile's hot call chain instead of hunting for a busy-loop.
5. **When a profile names a hot function, check whether its cost scales with total accumulated history or just the new input.** A function that re-scans/re-copies/re-validates a growing buffer from the start on every call is O(n²) in total bytes processed even though each call looks cheap alone — this is the bug class found in `internal/telemetry/live.go` and `internal/telemetry/framing.go` (see the guide above). Confirm empirically with a throwaway test that times the function at a few increasing sizes (e.g. 5k/20k/80k/320k) before and after a fix — total time scaling by the same factor as the size (4x size → ~4x time) is linear; total time scaling by that factor *squared* (4x size → ~16x time, i.e. time-per-item itself keeps growing) is quadratic.
6. **`bridgectl login`'s config-path auto-discovery can target the production config even under an isolated `BRIDGECTL_STATE_DIR`.** `defaultServerConfigPath` in `cmd/bridgectl/server.go` falls through to `~/.config/bridgectl/config.yaml` when `<BRIDGECTL_STATE_DIR>/bridge.yaml` doesn't exist yet. Always seed that isolated file first (e.g. copy `config/bridge-repo-dev.yaml`) before running `login` against a dev state dir, or you risk rewriting the production service's `control`/`telemetry` credential paths.

## Google login authentication

When logging in with `GOOGLE_` environment variables, use only Google
Authenticator TOTP generated from the matching OTP secret: `GOOGLE_2FA_SECRET`
for the primary account or `GOOGLE_SECONDARY_2FA_SECRET` for the secondary account.
Select the Authenticator/code challenge explicitly. Never use Google Prompt,
“tap Yes” on a phone, mobile-device approval, push notifications, SMS, or another
fallback authentication method.

If the matching OTP secret is missing or Google does not offer the Authenticator
challenge, stop that login attempt and report the blocker. Do not switch to a
mobile-device approval flow. Never print, log, screenshot, or commit passwords,
OTP secrets, generated codes, or authenticated session cookies.

## Installed agent rules

Created by Ballast. Do not edit this section.

### Repository Tool Policy

- Check `.rulesrc.json` `tools` before adding, installing, or running language tooling.
- Configured tools: docker=docker,hadolint,trivy; go=go,gofumpt,golangci-lint; typescript=pnpm,corepack.
- For TypeScript commands, prefer `pnpm`/`pnpm exec` over `npm`/`npx` when the command is project-scoped.

Read and follow these rule files in `.codex/rules/` when they apply:

- `.codex/rules/common/local-dev-autonomy.md` — Rules for common/local-dev-autonomy
- `.codex/rules/common/local-dev-badges.md` — Rules for common/local-dev-badges
- `.codex/rules/common/local-dev-env.md` — Rules for common/local-dev-env
- `.codex/rules/common/local-dev-license.md` — Rules for common/local-dev-license
- `.codex/rules/common/docs.md` — Rules for common/docs
- `.codex/rules/common/cicd.md` — Rules for common/cicd
- `.codex/rules/common/publishing.md` — Rules for common/publishing
- `.codex/rules/common/publishing-cli.md` — Rules for common/publishing-cli
- `.codex/rules/common/publishing-libraries.md` — Rules for common/publishing-libraries
- `.codex/rules/common/publishing-apps.md` — Rules for common/publishing-apps
- `.codex/rules/common/git-hooks.md` — Rules for common/git-hooks
- `.codex/rules/typescript/typescript-linting.md` — Rules for typescript/linting
- `.codex/rules/typescript/typescript-logging.md` — Rules for typescript/logging
- `.codex/rules/typescript/typescript-testing.md` — Rules for typescript/testing
- `.codex/rules/go/go-linting.md` — Rules for go/linting
- `.codex/rules/go/go-logging.md` — Rules for go/logging
- `.codex/rules/go/go-testing.md` — Rules for go/testing
- `.codex/rules/docker/docker-linting.md` — Rules for docker/linting
- `.codex/rules/docker/docker-logging.md` — Rules for docker/logging
- `.codex/rules/docker/docker-testing.md` — Rules for docker/testing

## Installed skills

Created by Ballast. Do not edit this section.

Read and use these skill files in `.codex/skills/` when they are relevant:

- `.codex/skills/github-health-check/SKILL.md` — run a comprehensive GitHub repository health check covering CI status, code quality, branch hygiene, and repo configuration
- `.codex/skills/github-pr-copilot-cycle/SKILL.md` — create or update a GitHub PR, request Copilot review, triage and fix Copilot comments, push fixes, check CI, and repeat up to three cycles
- `.codex/skills/ballast-audit/SKILL.md` — audit a Ballast installation for stale, unowned, oversized, and irrelevant rules and skills, and report the narrowest config that still covers the repository
