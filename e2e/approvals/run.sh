#!/usr/bin/env bash
# No real model traffic, host credentials, agent sockets or project mounts.
set -euo pipefail

cd "$(dirname "$0")/../.."
./scripts/require-disposable-ci.sh
tmp="$(mktemp -d)"
image="bridgectl-approvals:${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}-$$"
cleanup() {
  docker image rm "$image" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT
out="$tmp/image"
mkdir "$out"
dpkg-deb -x "${1:?expected candidate .deb}" "$tmp/pkg"
install -m 0555 "$tmp/pkg/usr/bin/bridgectl" "$out/bridgectl"
go test -c -o "$out/driver" ./e2e/approvals
install -m 0444 e2e/approvals/{codex,claude_fixture}.py "$out/"

fetch() {
  curl -qfsSL --proto '=https' --proto-redir '=https' --retry 3 --max-time 180 "$1" -o "$2"
}

# Match the digest in the Codex executor allowlist and the Claude npm lockfile.
fetch https://github.com/openai/codex/releases/download/rust-v0.174.0/codex-x86_64-unknown-linux-musl.tar.gz "$tmp/codex.tgz"
tar -xOzf "$tmp/codex.tgz" -- codex-x86_64-unknown-linux-musl > "$out/codex"
echo "3ad531ae35b6619a9a6545d8d337aefb6efe9a63c7595da813a2c1e837944c1f  $out/codex" | sha256sum -c -
fetch https://registry.npmjs.org/@anthropic-ai/claude-code-linux-x64/-/claude-code-linux-x64-2.1.332.tgz "$tmp/claude.tgz"
integrity='f4JWhzwYutJIHScC7/dYOPX6s28tt7ZADhsOi8zwOHq5fFPEuUeChh2NMfinSg0GrUckYxaeebC4h0DqiKzLcw=='
if [[ "$(openssl dgst -sha512 -binary "$tmp/claude.tgz" | openssl base64 -A)" != "$integrity" ]]; then
  echo 'Claude archive digest mismatch' >&2
  exit 1
fi
tar -xOzf "$tmp/claude.tgz" -- package/claude > "$out/claude"
chmod 0555 "$out"/{claude,codex,driver}

docker build -q -t "$image" -f - "$out" <<'DOCKERFILE'
FROM ubuntu:24.04
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends python3 git ca-certificates \
 && useradd -m -U -u 10001 -s /bin/bash worker
WORKDIR /opt
COPY bridgectl driver codex claude codex.py claude_fixture.py ./
ENV BRIDGECTL_E2E_BINARY=/opt/bridgectl BRIDGECTL_E2E_DRIVER=/opt/driver \
    CODEX_E2E_BINARY=/opt/codex CLAUDE_E2E_BINARY=/opt/claude
USER worker
DOCKERFILE

failed=0
for fixture in codex.py claude_fixture.py; do
  echo "Running native approval test $fixture"
  docker run --rm --network none --read-only --tmpfs /tmp:rw,exec,mode=1777,size=768m \
    --cap-drop=ALL --security-opt=no-new-privileges --pids-limit=256 --memory=3g --cpus=2 \
    "$image" python3 -u "/opt/$fixture" || failed=1
done
exit "$failed"
