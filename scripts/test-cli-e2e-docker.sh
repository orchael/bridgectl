#!/usr/bin/env bash
set -euo pipefail

# The common runner uses only tracked source and never shares Docker Compose
# project names, host sockets, credentials or process namespaces with tests.
script_dir="$(cd "$(dirname "$0")" && pwd)"
exec "$script_dir/run-go-tests-isolated.sh" test-cli-e2e-inner.sh
