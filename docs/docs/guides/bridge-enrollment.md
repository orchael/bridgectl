# Bridge enrollment

Bridge is optional. A bridgectl installation remains fully usable in standalone mode until `bridgectl login` is run.

## Log in

The production default is `https://bridge.orchael.com`. With v1.4.0 or newer:

```sh
bridgectl login https://bridge.orchael.com
```

The positional URL and `--bridge` are equivalent explicit selectors; use only
one. Either overrides the environment and saved enrollment URL. Development
and end-to-end testing can select the development service explicitly:

```sh
BRIDGECTL_BRIDGE_URL=https://bridge.orchael.dev bridgectl login
```

The equivalent flag is `bridgectl login --bridge https://bridge.orchael.dev`. The flag takes precedence over `BRIDGECTL_BRIDGE_URL`, which takes precedence over a previously saved enrollment URL, followed by the production default.

Login uses Bridge's device authorization flow. bridgectl displays a short code, opens `/device` when a local browser opener is available, and polls until the browser approval succeeds. Google authentication and organization selection happen in Bridge; bridgectl never receives Google tokens, passwords, cookies, or Auth.js sessions.

On a headless machine or over SSH with no local browser, pass `--no-browser` to print the authorization URL and code instead of attempting to open a browser:

```sh
bridgectl login https://bridge.orchael.com --no-browser
```

The server name shown in Bridge for this installation comes from, in order:
`--name`, `machine.name` in the user's
`~/.config/bridgectl/projects.yaml` (or `$XDG_CONFIG_HOME/bridgectl/projects.yaml`),
the `name` field in the daemon's YAML config (`config/bridge.yaml`), then the
OS hostname. A stable user-configured name is useful when a hostname is
temporary or ambiguous. Pass `--name` to set it explicitly for this login:

```sh
bridgectl login https://bridge.orchael.com --name prod-worker-3
```

Polling honors the documented protocol exactly: on `slow_down`, bridgectl keeps the greatest of its current interval, the server-returned `interval`, and the `Retry-After` header, and never reduces it; `authorization_pending` continues at the current interval; `access_denied`, `expired_token`, and `invalid_grant` stop the login with that error. The successful exchange response carries an `api_version` field (currently `v1`); bridgectl rejects an enrollment whose `api_version` it does not recognize instead of silently persisting a credential issued under an incompatible protocol.

To skip Bridge's organization picker when the target organization is already known, pass its name (not an ID — bridgectl has no way to know Bridge's internal organization IDs):

```sh
bridgectl login --organization "Acme Inc"
# or
BRIDGECTL_ORGANIZATION="Acme Inc" bridgectl login
```

`--organization` takes precedence over `BRIDGECTL_ORGANIZATION`. Bridge only honors this hint when the signed-in user is a member of an organization with that exact (case-insensitive) name — it is never a substitute for real membership, and any other case (no hint, no match, or more than one membership and no hint) falls back to Bridge auto-creating a home organization for brand-new users or showing its own picker when there's a genuine choice to make.

After approval, bridgectl stores enrollment metadata in `bridge-enrollment.json` and the telemetry-only `brc_` credential in `bridge-credentials.json` beneath the bridgectl state directory. Both files are restricted to the current user. The credential is never printed or included in `whoami` or `doctor` output.

Login writes Bridge telemetry settings only when an explicit telemetry collector URL is not already configured. Existing standalone telemetry settings therefore remain authoritative.

Enrollment also configures the returned outbound WSS control endpoint and a
separate `bri_` control credential. No inbound port, Tailscale or step-ca setup
is required for Bridge-managed operation. Existing explicitly configured direct
listeners remain supported. If the daemon config also has a `step_ca` block, login
prints a warning: Step CA only serves the direct listener. If Step CA is unreachable,
the daemon keeps Bridge control running and disables only the direct listener until
Step CA recovers (see [Step CA and Bridge](../security/step-ca.md#step-ca-and-bridge)). Login starts a daemon when needed and asks a running
daemon to reload telemetry and control configuration without stopping sessions.
It waits for the daemon to acknowledge activation and, when control is provisioned,
for Bridge to confirm the connection. Existing sessions are included in its initial
snapshot. Provider, listener, and security configuration are not reloaded.

If activation fails, enrollment remains saved and login returns an error. Run
`bridgectl doctor`, resolve the reported connectivity or credential problem, and
retry `bridgectl login`; an existing enrollment is activated again without another
browser authorization. A daemon from an older release must be upgraded and
restarted once before it can handle reload requests. Finish active work before
that upgrade restart because the ai-desktop systemd unit stops its process group.

See [production ai-desktop setup](production-bridge.md) for the exact upgrade
and first-acceptance commands.

## Status and logout

```sh
bridgectl whoami
bridgectl doctor
bridgectl logout
```

`whoami` reports the Bridge origin, the organization (name when Bridge provides one, otherwise its identifier, plus a link to the organization when Bridge returns one) and installation identifiers, and login status. `doctor` reports enrollment, a best-effort network reachability check against the enrolled Bridge origin, and telemetry configuration, all without secrets. `logout` rewrites any Bridge-managed telemetry settings before removing local enrollment metadata and secret material, so a failure to update `bridge.yaml` fails the logout loudly instead of leaving it pointing at a deleted credential; standalone bridgectl configuration is left untouched. The current Bridge device protocol does not expose an installation revocation endpoint to the telemetry-only credential, so logout reports that remote revocation is unavailable rather than claiming it occurred.

## Development integration

Normal sessions use the existing collector and spool. When enrollment supplies a telemetry endpoint and no explicit collector is configured, the collector sends HTTPS segment uploads with `Authorization: Bearer brc_...` to that endpoint. TLS verification remains enabled; HTTP downgrade and URL query/fragment origins are rejected.
