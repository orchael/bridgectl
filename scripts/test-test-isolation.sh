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
mkdir -p "$fixture/host/home/other/.config/bridgectl"
printf '%s\n' 54321 > "$fixture/host/home/other/.config/bridgectl/server.pid"
if ! "$root/scripts/host-server-marker.sh" "$fixture/host"; then
  echo "another user's server marker was missed" >&2
  exit 1
fi
mkdir -p "$fixture/private/home/other/.config/bridgectl"
chmod 000 "$fixture/private/home/other/.config/bridgectl"
if ! "$root/scripts/host-server-marker.sh" "$fixture/private"; then
  echo "another user's private state directory was treated as safe" >&2
  exit 1
fi
chmod 700 "$fixture/private/home/other/.config/bridgectl"

# The runtime also inspects the created container before starting tests.
for flag in '--network none' '--ipc private' '--user 65534:65534' '--cap-drop ALL' '--read-only'; do
  if ! grep -Fq -- "$flag" "$runner"; then
    echo "missing isolation flag: $flag" >&2
    exit 1
  fi
done
for flag in '--memory 4g' '--memory-swap 4g' 'size=3072m' '--env GOFLAGS=-p=2'; do
  if ! grep -Fq -- "$flag" "$runner"; then
    echo "missing bounded test resource: $flag" >&2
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
if ! grep -Fq 'FROM node:24-bookworm AS node' "$root/scripts/Dockerfile.test-go"; then
  echo 'isolated Go test image lacks the Node 24 test prerequisite' >&2
  exit 1
fi
if ! grep -Fq 'docker exec "$container" cat /tmp/work/coverage.out' "$runner" ||
   grep -Fq 'docker cp "$container:/tmp/work/coverage.out"' "$runner"; then
  echo 'coverage must be streamed from the live private container' >&2
  exit 1
fi
if BRIDGECTL_TEST_ENV=github-hosted GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted RUNNER_OS=Linux BRIDGECTL_STATE_DIR="$fixture/.config/bridgectl" "$guard" >/dev/null 2>&1; then
  echo 'hosted marker bypassed visible live state' >&2
  exit 1
fi
mkdir -p "$fixture/repo" "$fixture/context"
git -C "$fixture/repo" init -q
printf 'old\n' > "$fixture/repo/deleted.txt"
printf 'old\n' > "$fixture/repo/modified.txt"
git -C "$fixture/repo" add deleted.txt modified.txt
mv "$fixture/repo/deleted.txt" "$fixture/repo/untracked.txt"
printf 'new\n' > "$fixture/repo/modified.txt"
"$root/scripts/copy-test-context.sh" "$fixture/repo" "$fixture/context"
if [[ -e "$fixture/context/deleted.txt" || -e "$fixture/context/untracked.txt" ]] ||
   [[ "$(cat "$fixture/context/modified.txt")" != new ]]; then
  echo 'context copy mishandled unstaged deletion or tracked modification' >&2
  exit 1
fi
echo 'test isolation guard and container plan passed'
