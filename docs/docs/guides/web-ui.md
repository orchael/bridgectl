---
title: Browser Access
---

`examples/web` is a Go HTTP server plus a Vite/React frontend. The browser talks to the Go server, and the Go server connects to a local bridge server or a remote bridge host.

## Open a local session in your browser

On Linux or macOS, build the CLI and its companion app from the repository root.
This uses the example's existing React terminal and Go server.

```bash
make build-cli web-build
bin/bridgectl web start
```

Open [http://127.0.0.1:41837](http://127.0.0.1:41837). Sign in as
`bridgectl` with the generated password printed by the command. Select a
running local session to see its terminal and send input. If you have no
local sessions yet, start one with `bridgectl` in your project directory.
The browser app connects to the local daemon and works without a Bridge account.

```bash
bin/bridgectl web status
bin/bridgectl web stop
```

Stopping the browser app disconnects browsers and leaves agent sessions running.
Restarting the browser app generates a fresh password. If you run outside
the checkout, pass `--app-dir /absolute/path/to/bridgectl/examples/web` to
`web start`. If port 41837 is occupied, use `--port` with each web subcommand.

## Access over Tailscale HTTPS

Enable MagicDNS and HTTPS certificates for your tailnet. On the machine running
the browser app, check existing Serve mappings, then proxy its loopback port
using [Tailscale Serve](https://tailscale.com/docs/reference/tailscale-cli/serve).
Use an unused HTTPS port if the root route on port 443 already serves another app.

```bash
tailscale serve status
tailscale serve --bg --https=443 http://127.0.0.1:41837
```

From another device connected to your tailnet, open the HTTPS URL printed by
Serve and enter the same browser credentials. Tailnet access rules apply.
Give the password only to people who should be able to control your sessions.
Use tailnet-only Serve for this terminal.

Remove the Serve mapping before stopping the browser app so the loopback port
can be reused safely. For a different HTTPS port, use the same value you
passed when you enabled Serve.

```bash
tailscale serve --bg --https=443 off
bin/bridgectl web stop
```

## Run the development example against a local daemon

Terminal 1, start the bridge server:

```bash
make build-cli
bin/bridgectl server start --direct
```

Terminal 2, start the web UI in production mode:

```bash
make web-start WEB_PORT=8080
```

Open `http://localhost:8080`. The web server binds to all interfaces by default. On a shared network, set `WEB_HOST=127.0.0.1` to bind to loopback only.

In the web UI:

1. Leave the remote host field empty for the local server.
2. Enter a project ID such as `local-demo`.
3. Select a provider that is configured on this machine.
4. Enter a repository path allowed by the bridge config.
5. Start the session.
6. Select the session to watch output and send input.

## Development Mode

The development mode uses Vite for frontend hot reload.

```bash
# Terminal 1
cd examples/web/server
go run . --port 8080 --vite-port 5173

# Terminal 2
cd examples/web/ui
pnpm install --frozen-lockfile
pnpm dev
```

Open `http://localhost:5173`.

## Docker Compose

The repository compose files build the bridge container and the current web example.

```bash
docker compose up --build
```

Open `http://localhost:3000`.

For hot reload:

```bash
docker compose -f docker-compose.yml -f docker-compose.local.yaml up --build --watch
```

Open `http://localhost:5173`.

## Connecting to a Remote Server

Remote connections use credentials from `~/.config/bridgectl/certs` on the machine running the web server. Enroll first:

```bash
bin/bridgectl client init \
  --step-ca-url https://<step-ca-tailnet-name>:9443 \
  --provisioner bridge-jwk \
  --target <remote-bridge-tailnet-name>:9445
```

Then run the web UI locally and enter the remote bridge hostname in the remote host field. You can switch between blank local mode and named remote hosts without restarting the web UI.
