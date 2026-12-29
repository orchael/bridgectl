#!/usr/bin/env bash
set -euo pipefail
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export HOME="$tmp/user home"
repo="$tmp/dev checkout"
mkdir -p "$repo"/{bin,scripts,config,cmd/bridgectl} "$HOME/.local/bin" "$HOME/.config/bridgectl"
cp Makefile go.mod "$repo/"
cp scripts/bridgectl-dev "$repo/scripts/"
cp config/bridge-repo-dev.yaml "$repo/config/"
touch "$repo/cmd/bridgectl/main.go"
cd "$repo"
dest="$HOME/.local/bin/bridgectl-dev"
state="$repo/.dev/launcher/state"
prod="$HOME/.config/bridgectl"
echo sentinel > "$prod/config.yaml"
export BRIDGECTL_STATE_DIR="$prod" XDG_CONFIG_HOME="$HOME/.config" CODEX_HOME="$prod"
export BRIDGECTL_BRIDGE_URL=https://prod.invalid BRIDGECTL_ENROLL_KEY=sentinel
unset BRIDGECTL_DEV_BINARY BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS
export PATH="$HOME/.local/bin:$PATH"
printf '#!/bin/sh\ntouch "%s"\n' "$tmp/production-called" > "$HOME/.local/bin/bridgectl"
chmod 700 "$HOME/.local/bin/bridgectl"
reject() {
    if "$@" >"$tmp/out" 2>&1; then echo "unexpected success: $*" >&2; exit 1; fi
    [[ ! -e "$tmp/production-called" && ! -s "$tmp/executed" ]]
}
echo unrelated > "$dest"
reject make install-dev-wrapper
reject make uninstall-dev-wrapper
[[ $(cat "$dest") == unrelated ]]
rm "$dest"
ln -s "$tmp/missing" "$dest"
reject make install-dev-wrapper
reject make uninstall-dev-wrapper
[[ $(readlink "$dest") == "$tmp/missing" ]]
unlink "$dest"
make install-dev-wrapper
make install-dev-wrapper
reject "$dest" --version

# A fake DEV executable checks isolation before doing anything else.
cat > bin/bridgectl <<'STUB'
#!/usr/bin/env bash
set -eu
echo ran >> "$PWD/../executed"
[[ $BRIDGECTL_STATE_DIR == "$PWD/.dev/launcher/state" ]]
[[ $HOME == "$PWD/.dev/launcher/home" && $XDG_CONFIG_HOME == "$HOME/.config" ]]
[[ $BRIDGECTL_BRIDGE_URL == https://bridge.orchael.dev ]]
[[ -z ${CODEX_HOME+x} && -z ${BRIDGECTL_ENROLL_KEY+x} ]]
[[ $BRIDGECTL_DEV_UNIX_ONLY == 1 ]]
[[ -s $BRIDGECTL_STATE_DIR/bridge.yaml ]]
printf '<%s>' "$0" "${BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS-unset}" "$@"
STUB
chmod 700 bin/bridgectl
# Concurrent first launches must all succeed against the same new profile.
# All callers must see the same fully published private configuration.
pids=()
for i in {1..24}; do
    "$dest" login > "$tmp/first-$i" 2> "$tmp/first-$i.err" &
    pids+=("$!")
done
for pid in "${pids[@]}"; do
    wait "$pid"
done
for i in {1..24}; do
    [[ $(cat "$tmp/first-$i") == "<$repo/bin/bridgectl><unset><login>" ]]
done
[[ $(stat -c %h "$state/bridge.yaml") == 1 ]]
[[ $(find "$state" -mindepth 1 -maxdepth 1 -type d | wc -l) == 0 ]]

cmp config/bridge-repo-dev.yaml "$state/bridge.yaml"
# Simulate abrupt termination immediately AFTER atomic publication, before
# TemporaryDirectory cleanup or the lock's finally block. The next launcher
# must accept the single-link config, not a permanently stranded hard link.
rm "$state/bridge.yaml"
set +e
/usr/bin/python3 -I - "$repo/scripts/bridgectl-dev" <<'PYCRASH'
import os
import runpy
import sys

ns = runpy.run_path(sys.argv[1])
prepare = ns["prepare"]
g = prepare.__globals__
original = g["publish_seed"]
def crash(seed, config):
    original(seed, config)
    os._exit(23)
g["publish_seed"] = crash
prepare()
PYCRASH
rc=$?
set -e
[[ $rc == 23 && $(stat -c %h "$state/bridge.yaml") == 1 ]]
[[ $("$dest" login) == "<$repo/bin/bridgectl><unset><login>" ]]
cmp config/bridge-repo-dev.yaml "$state/bridge.yaml"

# Force one entry to disappear exactly as lstat is called. This models the
# concurrent daemon deletion without timing-dependent loops.
/usr/bin/python3 -I - "$repo/scripts/bridgectl-dev" <<'PYVANISH'
import runpy
import sys
from pathlib import Path
from unittest.mock import patch

ns = runpy.run_path(sys.argv[1])
prepare = ns["prepare"]
g = prepare.__globals__
target = g["STATE"] / "vanishing-test-entry"
target.write_text("temporary")
original = Path.lstat
def vanished(path, *args, **kwargs):
    if path == target:
        target.unlink()
    return original(path, *args, **kwargs)
with patch.object(Path, "lstat", vanished):
    prepare()
assert not target.exists()
PYVANISH

echo enrolled > "$state/bridge.yaml"
# A concurrent creator must win without having its enrollment replaced.
/usr/bin/python3 -I - "$repo/scripts/bridgectl-dev" <<'PYEXISTS'
import runpy
import sys

ns = runpy.run_path(sys.argv[1])
publish = ns["publish_seed"]
g = publish.__globals__
seed = g["STATE"] / "no-overwrite-test"
seed.write_text("would overwrite")
publish(seed, g["STATE"] / "bridge.yaml")
assert seed.read_text() == "would overwrite"
assert (g["STATE"] / "bridge.yaml").read_text() == "enrolled\n"
seed.unlink()
PYEXISTS
echo "$state/server.sock" > "$state/server.addr"
other="$tmp/another build"
mkdir -p "$other"
cp -R bin cmd go.mod "$other/"
[[ $(BRIDGECTL_DEV_BINARY="$other/bin/bridgectl" BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS=1 \
    "$dest" session start 'two words' '' '*' --flag) == "<$other/bin/bridgectl><1><session><start><two words><><*><--flag>" ]]
[[ $(cat "$state/bridge.yaml") == enrolled ]]
: > "$tmp/executed"

reject "$dest" server start --direct --listen 127.0.0.1:9445
reject "$dest" server start --listen=127.0.0.1:9445 --direct
reject "$dest" server start --direct --mode tls
reject "$dest" server start --mode=mtls --direct
reject "$dest" server start --mode secure --direct
[[ $("$dest" server start --direct --mode local) == *"<server><start><--direct><--mode><local>" ]]
[[ $("$dest" server stop --direct) == *"<server><stop><--direct>" ]]
[[ $("$dest" session start --mode structured .) == *"<session><start><--mode><structured><.>" ]]
: > "$tmp/executed"

for bad in '' bin/bridgectl "$repo/bin/../bin/bridgectl" "$tmp/missing" "$HOME/.local/bin/bridgectl"; do
    reject env BRIDGECTL_DEV_BINARY="$bad" "$dest"
done
chmod 777 "$other/bin/bridgectl"
reject env BRIDGECTL_DEV_BINARY="$other/bin/bridgectl" "$dest"
rm "$other/bin/bridgectl"
ln -s "$HOME/.local/bin/bridgectl" "$other/bin/bridgectl"
reject env BRIDGECTL_DEV_BINARY="$other/bin/bridgectl" "$dest"
# The stable profile lock must not point outside the isolated profile.
lock="$repo/.dev/launcher/.prepare.lock"
rm "$lock"
ln -s "$prod/config.yaml" "$lock"
reject "$dest" login
rm "$lock"
ln "$prod/config.yaml" "$lock"
reject "$dest" login
rm "$lock"
touch "$lock"
chmod 666 "$lock"
reject "$dest" login
rm "$lock"
[[ $(cat "$prod/config.yaml") == sentinel ]]
echo "$prod/server.sock" > "$state/server.addr"
reject "$dest" server status
rm "$state/server.addr" "$state/bridge.yaml"
ln -s "$prod/config.yaml" "$state/bridge.yaml"
reject "$dest" login
[[ $(cat "$prod/config.yaml") == sentinel ]]
make uninstall-dev-wrapper
[[ ! -L $dest && -L $state/bridge.yaml ]]
echo 'DEV launcher checks passed'
