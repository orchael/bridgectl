#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
guard="$root/scripts/require-test-isolation.sh"
runner="$root/scripts/run-go-tests-isolated.sh"

if BRIDGECTL_TEST_ENV=container HOME=/tmp/home "$guard" >/dev/null 2>&1; then
  echo 'spoofed container marker passed isolation guard' >&2
  exit 1
fi
if BRIDGECTL_TEST_ENV=github-hosted GITHUB_ACTIONS=false RUNNER_OS=Linux "$guard" >/dev/null 2>&1; then
  echo 'spoofed CI marker passed isolation guard' >&2
  exit 1
fi

fixture="$(mktemp -d)"
trap 'rm -rf -- "$fixture"' EXIT
mkdir -p "$fixture/.config/bridgectl"
printf '%s\n' '12345' > "$fixture/.config/bridgectl/server.pid"
if HOME="$fixture" "$runner" test-go.sh >"$fixture/refusal.log" 2>&1; then
  echo 'live server marker did not block tests' >&2
  exit 1
fi
if ! grep -Fq 'local bridgectl server marker is present' "$fixture/refusal.log"; then
  echo 'test runner did not refuse before Docker' >&2
  exit 1
fi

# The runtime also inspects the created container before starting tests.
for flag in '--network none' '--ipc private' '--user 65534:65534' '--cap-drop ALL' '--read-only'; do
  if ! grep -Fq -- "$flag" "$runner"; then
    echo "missing isolation flag: $flag" >&2
    exit 1
  fi
done
if grep -Eq -- '--(volume|mount|privileged|pid host|network host)' "$runner"; then
  echo 'runner contains a forbidden host-sharing flag' >&2
  exit 1
fi
if ! grep -Fq 'export DOCKER_CONFIG="$config_dir"' "$runner" ||
   grep -Fq 'DOCKER_CONFIG="$context/' "$runner"; then
  echo 'Docker client config must stay outside the source context' >&2
  exit 1
fi
if ! grep -Fq 'GO_COVERAGE_THRESHOLD=${GO_COVERAGE_THRESHOLD:-75}' "$runner"; then
  echo 'runner must preserve a nondefault coverage threshold' >&2
  exit 1
fi
if ! grep -Fq 'Docker must use the local default Unix endpoint' "$runner"; then
  echo 'runner must reject Docker context changes' >&2
  exit 1
fi
echo 'test isolation guard and container plan passed'
