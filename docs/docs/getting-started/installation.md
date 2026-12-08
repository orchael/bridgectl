---
title: Installation
---

## apt (Ubuntu)

Install `bridgectl` from the signed apt repository:

```bash
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://orchael.github.io/bridgectl/apt/bridgectl-archive-keyring.asc \
  | sudo gpg --dearmor -o /etc/apt/keyrings/bridgectl.gpg
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/bridgectl.gpg] \
  https://orchael.github.io/bridgectl/apt noble main" \
  | sudo tee /etc/apt/sources.list.d/bridgectl.list >/dev/null
sudo apt-get update
sudo apt-get install -y bridgectl
systemctl --user enable --now bridge.service
```

**Supported suites:** `noble` (24.04 LTS) and `plucky` (25.04). Replace `noble` with `plucky` if you are on Ubuntu 25.04.

Run `systemctl --user` as the login user who will run the server. The package
ships a user unit named `bridge.service`; it does not ship a system unit named
`bridgectl.service`. If your host supplies a custom user unit, such as an
ai-desktop's `bridgectl.service`, use that unit instead and do not enable both.

Install [`env-secrets`](https://github.com/markcallen/env-secrets) for the same
login user (`npm install -g env-secrets`) and make sure its executable is on
the server's `PATH`. The macOS `bridgectl server install-agent` command checks
for it and prints this install command if it is missing. `make check-deps` also
reports whether it is available.

If you configure AWS secrets for agent sessions, install
[`env-secrets`](https://github.com/markcallen/env-secrets) for the same login
user (`npm install -g env-secrets`) and make sure its executable is on the
server's `PATH`. The macOS `bridgectl server install-agent` command and
`make check-deps` check for it and print this install command if it is missing.

## Upgrade a running server

As the bridge login user, run:

```bash
bridgectl update
```

`update` stops without changing anything if sessions are active, because the
server restart ends them; `bridgectl update --force` continues anyway. It then
upgrades the package (using `sudo` for apt), restarts the active
`bridge.service` or `bridgectl.service` user unit on the new binary, and ends
with `bridgectl doctor` so you can confirm the server runs the new version. See
the [CLI update reference](../reference/cli.md#updates).

If you upgrade with apt directly, the already running server keeps using the
old executable until its owning user service restarts. Running `bridgectl
update` afterward restarts it when that server is 1.9.5 or newer; an older
server predates the update safeguards, so restart the unit your host uses by
hand after active sessions finish:

```bash
bridgectl session list
systemctl --user status bridge.service bridgectl.service
systemctl --user daemon-reload
```

Then restart only the unit that is active. For a standalone package
installation:

```bash
systemctl --user restart bridge.service
bridgectl doctor
```

For an ai-desktop with its custom user unit:

```bash
systemctl --user restart bridgectl.service
bridgectl doctor
```

`bridgectl doctor` reports when the running server version differs from the
installed CLI. Do not enable `bridge.service` on a host that already uses a
custom bridge unit.

`doctor` also checks the `node` on `PATH` against `.nvmrc` in the provider
root. The `.nvmrc` major is a minimum, matching `"engines": {"node": ">=24"}`
in `package.json`: Node 24 or any newer major passes, and an older major is
reported as a problem.

## GitHub Releases

Download pre-built binaries from [GitHub Releases](https://github.com/orchael/bridgectl/releases).

## Build from Source

See [Prepare a Local Machine](./local-machine.md) for full build instructions.

```bash
git clone https://github.com/orchael/bridgectl.git
cd bridgectl
make build-cli
```

The build writes `bin/bridgectl`.
