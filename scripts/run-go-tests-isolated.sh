#!/usr/bin/env bash
set -euo pipefail

case "${1:-}" in
  test-go.sh|test-go-coverage.sh|check-go-coverage.sh|test-cli-e2e-inner.sh|test-telemetry-e2e-inner.sh) target="$1" ;;
  *) echo 'unsupported isolated Go test target' >&2; exit 2 ;;
esac

root="$(cd "$(dirname "$0")/.." && pwd)"
if [[ "$(git -C "$root" rev-parse --show-toplevel)" != "$root" ]]; then
  echo 'refusing tests outside the repository root' >&2
  exit 2
fi
for state_marker in "${HOME:-}/.config/bridgectl/server.pid" "${XDG_CONFIG_HOME:-}/bridgectl/server.pid" "${BRIDGECTL_STATE_DIR:-}/server.pid"; do
  if [[ -f "$state_marker" ]]; then
    echo 'refusing tests: a local bridgectl server marker is present; use disposable CI' >&2
    exit 2
  fi
done
if "$root/scripts/host-server-marker.sh"; then
  echo 'refusing tests: another account may have a live bridgectl server' >&2
  exit 2
fi
if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
  echo 'refusing tests: Docker is unavailable' >&2
  exit 2
fi
# The private Docker config used below has no saved contexts. Refuse a
# nondefault or overridden endpoint instead of silently switching daemons.
if [[ -n "${DOCKER_HOST:-}" || -n "${DOCKER_CONTEXT:-}" ]] ||
   [[ "$(docker context show)" != default ]] ||
   [[ "$(docker context inspect default --format '{{.Endpoints.docker.Host}}')" != unix:///var/run/docker.sock ]]; then
  echo 'refusing tests: Docker must use the local default Unix endpoint' >&2
  exit 2
fi

# A Docker build can consume host memory before the capped test container
# starts. Refuse to build on a busy workstation rather than endanger a daemon.
available_kib="$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)"
if [[ ! "$available_kib" =~ ^[0-9]+$ ]] || (( available_kib < 5 * 1024 * 1024 )); then
  echo 'refusing tests: less than 5 GiB host memory available for isolated build' >&2
  exit 2
fi

context="$(mktemp -d "${TMPDIR:-/tmp}/bridgectl-test-context.XXXXXXXX")"
config_dir="$(mktemp -d "${TMPDIR:-/tmp}/bridgectl-docker-config.XXXXXXXX")"
export DOCKER_CONFIG="$config_dir"
container=''
image_tag="bridgectl-isolated-test:$(basename "$context")"
coverage_temp=''
report_temp=''
report_name=''
report_dir="$root/test-results"
cleanup() {
  if [[ -n "$container" ]]; then docker rm -f "$container" >/dev/null 2>&1 || true; fi
  docker image rm "$image_tag" >/dev/null 2>&1 || true
  if [[ -n "$coverage_temp" ]]; then rm -f -- "$coverage_temp"; fi
  if [[ -n "$report_temp" ]]; then rm -f -- "$report_temp"; fi
  rm -rf -- "$context"
  rm -rf -- "$config_dir"
}
trap cleanup EXIT
case "$target" in
  test-go-coverage.sh) rm -f -- "$root/coverage.out" "$root/coverage.html" ;;
  test-go.sh)
    report_name='unit-tests.xml'
    report_dir="${JUNIT_DIR:-test-results}"
    [[ "$report_dir" == /* ]] || report_dir="$root/$report_dir"
    rm -f -- "$report_dir/$report_name"
    ;;
  test-cli-e2e-inner.sh)
    report_name='cli-e2e.xml'
    rm -f -- "$report_dir/$report_name"
    ;;
esac
if [[ "$(docker context show)" != default ]] ||
   [[ "$(docker context inspect default --format '{{.Endpoints.docker.Host}}')" != unix:///var/run/docker.sock ]]; then
  echo 'refusing tests: private Docker configuration changed the endpoint' >&2
  exit 2
fi

# Only tracked working-tree files enter the build context. This excludes
# local .env, state, agent homes, credentials, and unrelated untracked files.
"$root/scripts/copy-test-context.sh" "$root" "$context"
if [[ ! -f "$context/scripts/Dockerfile.test-go" ]]; then
  echo 'refusing tests: the isolated Dockerfile is not tracked' >&2
  exit 2
fi

docker build --tag "$image_tag" -f "$context/scripts/Dockerfile.test-go" "$context"
container="$(docker create \
  --network none --ipc private --user 65534:65534 \
  --cap-drop ALL --security-opt no-new-privileges --read-only \
  --pids-limit 256 --memory 4g --memory-swap 4g --cpus 2 \
  --tmpfs /tmp:rw,nosuid,nodev,exec,size=3072m,mode=1777 \
  --env BRIDGECTL_TEST_ENV=container --env HOME=/tmp/home \
  --env TMPDIR=/tmp --env GOCACHE=/tmp/go-build \
  --env GOMAXPROCS=2 --env GOFLAGS=-p=2 \
  --env "GO_COVERAGE_THRESHOLD=${GO_COVERAGE_THRESHOLD:-75}" \
  --env GOPROXY=off --env GOSUMDB=off --env GOTOOLCHAIN=local \
  "$image_tag" /bin/bash -c \
  'mkdir -p /tmp/home /tmp/work && cp -R /src/. /tmp/work/ && cd /tmp/work || exit 1; if "./scripts/$1"; then result=0; else result=$?; fi; printf "%s\n" "$result" > /tmp/test.exit.tmp && mv /tmp/test.exit.tmp /tmp/test.exit; while :; do sleep 3600; done' \
  bash "$target")"

shape="$(docker inspect -f '{{.HostConfig.NetworkMode}}|{{.HostConfig.PidMode}}|{{.HostConfig.IpcMode}}|{{.HostConfig.Privileged}}|{{.HostConfig.ReadonlyRootfs}}|{{.Config.User}}' "$container")"
binds="$(docker inspect -f '{{json .HostConfig.Binds}}|{{json .HostConfig.Mounts}}' "$container")"
cap_drop="$(docker inspect -f '{{json .HostConfig.CapDrop}}' "$container")"
security="$(docker inspect -f '{{json .HostConfig.SecurityOpt}}' "$container")"
limits="$(docker inspect -f '{{.HostConfig.Memory}}|{{.HostConfig.MemorySwap}}|{{.HostConfig.PidsLimit}}|{{.HostConfig.NanoCpus}}' "$container")"
if [[ "$shape" != 'none||private|false|true|65534:65534' ]] ||
   [[ "$binds" != 'null|null' && "$binds" != '[]|[]' ]] ||
   [[ "$cap_drop" != '["ALL"]' ]] ||
   [[ "$security" != '["no-new-privileges"]' ]] ||
   [[ "$limits" != '4294967296|4294967296|256|2000000000' ]]; then
  echo 'refusing tests: Docker did not create the required private, unmounted container' >&2
  exit 2
fi

docker start "$container" >/dev/null
if ! timeout 25m bash -c '
  while ! docker exec "$1" test -f /tmp/test.exit >/dev/null 2>&1; do
    if [[ "$(docker inspect -f "{{.State.Running}}" "$1")" != true ]]; then exit 1; fi
    sleep 1
  done' bash "$container"; then
  docker logs "$container" >&2 || true
  echo 'isolated test container timed out or exited before reporting a result' >&2
  exit 1
fi
result="$(docker exec "$container" cat /tmp/test.exit)"
docker logs "$container"
if [[ ! "$result" =~ ^[0-9]+$ ]]; then
  echo 'isolated test container returned an invalid exit code' >&2
  exit 1
fi
if [[ "$target" == test-go-coverage.sh && "$result" == 0 ]]; then
  if ! docker exec "$container" test -s /tmp/work/coverage.out; then
    echo 'isolated tests passed without a coverage report' >&2
    exit 1
  fi
  coverage_temp="$(mktemp "$root/.coverage-out.XXXXXXXX")"
  docker exec "$container" cat /tmp/work/coverage.out > "$coverage_temp"
  mv -- "$coverage_temp" "$root/coverage.out"
  coverage_temp=''
fi
if [[ -n "$report_name" ]]; then
  if docker exec "$container" test -s "/tmp/work/test-results/$report_name"; then
    mkdir -p "$report_dir"
    report_temp="$(mktemp "$report_dir/.junit.XXXXXXXX")"
    docker exec "$container" cat "/tmp/work/test-results/$report_name" > "$report_temp"
    mv -- "$report_temp" "$report_dir/$report_name"
    report_temp=''
  elif [[ "$result" == 0 ]]; then
    rm -f -- "$report_dir/$report_name"
    echo "isolated tests passed without a JUnit report: $report_name" >&2
    exit 1
  else
    rm -f -- "$report_dir/$report_name"
    echo "isolated tests produced no JUnit report: $report_name" >&2
  fi
fi
exit "$result"
