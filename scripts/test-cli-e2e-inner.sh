#!/usr/bin/env bash
set -euo pipefail
./scripts/require-test-isolation.sh
mkdir -p test-results
gotestsum --junitfile test-results/cli-e2e.xml -- -v -count=1 -race -timeout 120s ./e2e/bridgectl/
