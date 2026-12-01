---
title: Repository startup with AWS secrets
---

Use one `.env-secrets.yaml` in a repository to choose its AWS Secrets Manager
secret. The ordinary `bridgectl <directory>` command still uses its normal
provider, project, timeout, and local server defaults. The selected secret is
loaded when each session starts, including when the server is already running.

## Guided setup

1. Install and sign in to the AWS CLI or another credential source accepted by
   `env-secrets`. Install `env-secrets` and Node.js on the machine running the
   bridgectl daemon. The AWS identity needs permission to read the named secret.
2. In the target repository, run `bridgectl configure .`. Answer with the AWS
   secret **name**, optional region, and optional profile. Never enter a secret
   value. For scripting, use:

   ```bash
   bridgectl configure /path/to/repo --secret team/repo --region us-east-1 --profile work
   ```

3. Review the generated `.env-secrets.yaml` and run:

   ```bash
   bridgectl "$PWD"
   ```

The configuration is non-secret metadata and can be committed if the secret
names and profile are suitable for your team. The command preserves other
keys in an existing `.env-secrets.yaml`. For multiple secrets, repeat
`--secret`; all names are loaded into the same provider environment. The CLI
does not create secrets or test access during setup. A failed lookup stops the
session before the provider starts, without printing secret values.

The minimal file is:

```yaml
provider: aws
profile: work
region: us-east-1
secrets:
  - name: team/repo
```

Omit `region` and `profile` to use the AWS default credential chain. If the
repository also has `.bridgectl.yaml` `setup` commands, those run before secret
injection; secret values are available to the provider, not to the setup
commands. The secret is retrieved for every new session so rotation does not
require a daemon restart. The daemon's `repo_setup.enabled` must remain enabled
(its default).

## Agent setup through MCP

Start the bundled stdio server with `bridgectl setup-mcp`. For an MCP client
that accepts a JSON configuration:

```json
{
  "mcpServers": {
    "bridgectl_setup": {
      "command": "bridgectl",
      "args": ["setup-mcp"]
    }
  }
}
```

The `configure_repository` tool accepts `directory`, `names`, `region`, and
`profile`. Only `directory` and `names` are required. It edits the same
`.env-secrets.yaml` file as the guided command and returns the next command to
run. Give this server to agents you trust to edit repository configuration.
The MCP server does not retrieve or expose secret values.
