#!/usr/bin/env bash
set -euo pipefail

if [[ "${BRIDGECTL_TEST_ENV:-}" == container ]] &&
   [[ -f /etc/bridgectl-test-runner ]] &&
   [[ "$(cat /etc/bridgectl-test-runner)" == bridgectl-isolated-go-tests-v1 ]] &&
   [[ -f /.dockerenv ]] &&
   [[ ! -S /var/run/docker.sock ]] &&
   [[ -z "${DOCKER_HOST:-}" ]] &&
   [[ ! -e /home/marka/.config/bridgectl/server.pid ]] &&
   [[ "${HOME:-}" == /tmp/home ]]; then
  exit 0
fi

# This job is pinned to a disposable GitHub-hosted Linux runner in ci.yml.
# Its checkout does not persist credentials, and no secret is passed to tests.
if [[ "${BRIDGECTL_TEST_ENV:-}" == github-hosted ]] &&
   [[ "${GITHUB_ACTIONS:-}" == true ]] &&
   [[ "${RUNNER_ENVIRONMENT:-}" == github-hosted ]] &&
   [[ "${RUNNER_OS:-}" == Linux ]]; then
  exit 0
fi

echo 'refusing Go tests: isolation is not demonstrable; use make test or a disposable GitHub-hosted runner' >&2
exit 2
