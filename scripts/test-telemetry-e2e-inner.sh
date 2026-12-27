#!/usr/bin/env bash
set -euo pipefail
./scripts/require-test-isolation.sh
go test -race -count=1 ./e2e/telemetry
