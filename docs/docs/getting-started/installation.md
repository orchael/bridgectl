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
systemctl --user enable --now bridgectl.service
```

**Supported suites:** `noble` (24.04 LTS) and `plucky` (25.04). Replace `noble` with `plucky` if you are on Ubuntu 25.04.

Run `systemctl --user` as the login user who will run the server. The package
ships `bridgectl.service` as a user unit, with `bridge.service` retained as an
alias for older installations. Enable one name only. The unit loads
`~/.config/bridgectl/agents.env` when present; managed hosts can add user
drop-ins for additional configuration and credentials.
The packaged unit limits total service memory, including agent processes, to
4 GiB. Hosts with less memory or different session capacity needs can set a
user-specific limit with `systemctl --user set-property bridgectl.service
MemoryMax=<size>`; this takes effect immediately and persists across restarts.

If you configure AWS secrets for agent sessions, install
[`env-secrets`](https://github.com/markcallen/env-secrets) for the same login
user (`npm install -g env-secrets`) and make sure its executable is on the
server's `PATH`. The macOS `bridgectl server install-agent` command and
`make check-deps` check for it. The installer warns if it is missing, and the
server blocks launches that require secrets until it is installed.

## Upgrade a running server

As the bridge login user, run:

```bash
bridgectl update
```

`update` stops without changing anything if sessions are active, because the
server restart ends them; `bridgectl update --force` continues anyway. It then
upgrades the package (using `sudo` for apt), restarts the user unit that owns
the running server (`bridge.service` or `bridgectl.service`) on the new binary, and ends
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
systemctl --user show bridge.service bridgectl.service -p FragmentPath -p MainPID
systemctl --user daemon-reload
```

Then restart only the unit that owns the running server. If both names report
the same `FragmentPath`, they are aliases; use `bridgectl.service`. If an
independent user-owned `bridge.service` is active, restart that unit instead.
For a standalone package installation using the alias:

```bash
systemctl --user restart bridgectl.service
bridgectl doctor
```

For a managed desktop with `bridgectl.service` user drop-ins:

```bash
systemctl --user restart bridgectl.service
bridgectl doctor
```

For an independent active legacy unit:

```bash
systemctl --user restart bridge.service
bridgectl doctor
```

`bridgectl doctor` reports when the running server version differs from the
installed CLI. Keep an existing `bridge.service` mask on managed desktops;
the package alias and `bridgectl.service` refer to one service on standalone hosts.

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
