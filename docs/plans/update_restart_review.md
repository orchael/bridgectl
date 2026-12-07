---
ticket: none
type: plan
status: approved
owner: Mark Allen
created: 2026-12-03
mode: mixed
related: [PR-344]
---
# Update restart review fixes

## Context

Bosun's review of [PR #344](https://github.com/orchael/bridgectl/pull/344) found that the update safeguards could miss concurrent and in-flight sessions, that `--force` could not recover an unhealthy server, and that TLS-only local servers could not be probed. This plan closes those gaps without adding a gRPC or protobuf contract.

## Scope

- In scope: a local maintenance lease held across update and restart; include pending session launches in listings; TLS-only client transport; `--force` recovery through a verified owner service; regression coverage and updated PRD acceptance criteria.
- Out of scope: changing the public Bridge RPC schema; changing restart behavior for unmanaged servers; live upgrade testing against user-managed systemd or launchd services.

## Constraints

- Keep the session gate local to the state directory and compatible with Linux, macOS, and Windows builds.
- Do not restart a server unless its owning service was verified from the server PID.
- `--force` may bypass active-session and health-check safeguards only when the service owner is known; final health and version verification remains required.

## Risks and Tradeoffs

- Risk: the update lease must remain effective if the package manager stops and restarts the daemon during installation.
- Tradeoff: session starts receive a temporary unavailable error during package update, in exchange for preventing new work from being accepted during the restart window.

## Execution Checklist

- [ ] Add cross-platform state-directory update lease; gate new launches and expose in-flight setup launches in session listings.
- [ ] Add TLS-only transport support to the client and honor `--force` for verified unhealthy servers.
- [ ] Add regression tests, update PRD/docs, pass CI, and complete Bosun review cycles (maximum three).

## Test Strategy

- Unit: lease exclusivity/release, start-gate rejection, pending-launch listing, TLS-only transport, forced recovery.
- Integration: existing `make test`, PR CI and package smoke checks.
- E2E: no live user service restart is planned in this PR; record that limitation.
- Failure-path tests: lease conflict, session starting during update, persistent health probe error, invalid TLS credentials.

## Rollback Strategy

- Trigger: a regression blocks local session starts or causes the wrong service to restart.
- Rollback steps: revert the update lease and probe changes on the PR branch.
- Validation after rollback: run `make test` and confirm existing update behavior.

## Follow-ups

- [ ] Live systemd and launchd upgrade checks remain outside this PR; add deployment smoke coverage when safe isolated hosts are available.

## Outcome

- Result: in progress.
- Evidence links/commands: Bosun review job `review-bridgectl-update-restart-server-9f2a4a02e8`; `make test` passed before review fixes.
