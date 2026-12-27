#!/usr/bin/env bash
set -euo pipefail
./scripts/require-test-isolation.sh
go test -v -count=1 -race -timeout 120s ./e2e/bridgectl/
