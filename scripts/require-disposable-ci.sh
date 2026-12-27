#!/usr/bin/env bash
set -euo pipefail

for marker in /home/*/.config/bridgectl/server.pid /root/.config/bridgectl/server.pid "${BRIDGECTL_STATE_DIR:-}/server.pid"; do
  if [[ -f "$marker" ]]; then
    echo 'refusing Compose E2E: live server state is visible' >&2
    exit 2
  fi
done

# Legacy multi-container E2E targets use a Docker daemon and optional DEV
# credentials. They may run only on a disposable hosted runner, not do-dev2.
if [[ "${BRIDGECTL_TEST_ENV:-}" == github-hosted ]] &&
   [[ "${GITHUB_ACTIONS:-}" == true ]] &&
   [[ "${RUNNER_ENVIRONMENT:-}" == github-hosted ]] &&
   [[ "${RUNNER_OS:-}" == Linux ]]; then
  exit 0
fi
echo 'refusing Compose E2E on a non-disposable host' >&2
exit 2
