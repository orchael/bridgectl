#!/usr/bin/env bash
set -euo pipefail
# Match the launcher's private files regardless of the caller's umask.
umask 077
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
checkout="$PWD/../dev checkout"
checkout=$(cd "$checkout" && pwd -P)
[[ $BRIDGECTL_STATE_DIR == "$checkout/.dev/launcher/state" ]]
[[ $HOME == "$checkout/.dev/launcher/home" && $XDG_CONFIG_HOME == "$HOME/.config" ]]
if [[ $PWD != "$checkout" ]]; then
    printf '%s\n' "$PWD" >> "$checkout/../caller-cwds"
    [[ $PWD == "${checkout%/*}/caller project" ]]
    [[ $(command -v node) == "$checkout/node_modules/.bin/node" ]]
    [[ $PATH != *"caller project"* ]]
    /usr/bin/python3 -I - "$BRIDGECTL_STATE_DIR/bridge.yaml" "$checkout" <<'PYROOT'
import json
from pathlib import Path
import sys

config, checkout = map(Path, sys.argv[1:])
header, field, template = config.read_bytes().split(b"\n", 2)
assert header == b"runtime:" and field.startswith(b"  provider_root: ")
root = Path(json.loads(field.split(b": ", 1)[1]))
assert root.is_absolute() and root == checkout
assert template == (checkout / "config/bridge-repo-dev.yaml").read_bytes()
for name in ("@openai/codex/bin/codex.js", "@anthropic-ai/claude-code/bin/claude.exe", ".bin/opencode"):
    relative = Path("node_modules") / name
    assert (root / relative).read_text().strip() == "trusted"
    assert relative.read_text().strip() == "decoy"
PYROOT
fi
[[ $BRIDGECTL_BRIDGE_URL == https://bridge.orchael.dev ]]
[[ -z ${CODEX_HOME+x} && -z ${BRIDGECTL_ENROLL_KEY+x} ]]
[[ -z ${CODEX_AUTH+x}${CLAUDE_CODE_OAUTH_TOKEN+x}${OPENAI_API_KEY+x}${BRIDGECTL_FACTORY_SOCKET+x} ]]
for key in BRIDGECTL_VERIFIED_CODEX_APPROVALS BRIDGECTL_CLAUDE_EXACT_APPROVALS BRIDGECTL_FACTORY_READ_V1; do
    if [[ -v $key ]]; then
        [[ ${!key} == 1 ]]
        printf '[%s]' "$key"
    fi
done
[[ $BRIDGECTL_DEV_UNIX_ONLY == 1 ]]
[[ -s $BRIDGECTL_STATE_DIR/bridge.yaml ]]
printf '<%s>' "$0" "${BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS-unset}" "$@"
STUB
chmod 700 bin/bridgectl
# Cold login and manual start must both anchor a new profile even when
# invoked by absolute path from an unrelated project with hostile PATH.
project="$tmp/caller project"
for name in @openai/codex/bin/codex.js @anthropic-ai/claude-code/bin/claude.exe .bin/opencode; do
    mkdir -p "$repo/node_modules/${name%/*}" "$project/node_modules/${name%/*}"
    echo trusted > "$repo/node_modules/$name"
    echo decoy > "$project/node_modules/$name"
done
for dir in "$repo" "$project"; do
    printf '#!/bin/sh\nexit 93\n' > "$dir/node_modules/.bin/node"
    chmod 700 "$dir/node_modules/.bin/node"
done
(
    cd "$project"
    export PATH="$project/node_modules/.bin:.:/usr/bin:/bin"
    export NVM_BIN="$project/node_modules/.bin"
    [[ $("$dest" login --no-browser) == "<$repo/bin/bridgectl><unset><login><--no-browser>" ]]
    cp "$state/bridge.yaml" "$tmp/expected.yaml"
    rm "$state/bridge.yaml"
    [[ $("$dest" server start --direct) == "<$repo/bin/bridgectl><unset><server><start><--direct>" ]]
    [[ $("$dest" session start ./relative) == "<$repo/bin/bridgectl><unset><session><start><./relative>" ]]
    printf '%s\n' "$project" "$project" "$project" | cmp - "$tmp/caller-cwds"
    cmp "$tmp/expected.yaml" "$state/bridge.yaml"
    rm "$state/bridge.yaml"
)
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

cmp "$tmp/expected.yaml" "$state/bridge.yaml"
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
cmp "$tmp/expected.yaml" "$state/bridge.yaml"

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

# Replace the name after open and before the descriptor check. A second
# unlink must terminate the bounded retry, never accept an unchecked file.
/usr/bin/python3 -I - "$repo/scripts/bridgectl-dev" <<'PYADDR'
import os
import runpy
import sys
from unittest.mock import patch

ns = runpy.run_path(sys.argv[1])
address = ns["STATE"] / "server.addr"
expected = str(ns["STATE"] / "server.sock")
other = ns["STATE"] / "other"
other.write_text(expected)
original = os.fstat

for case in ("gone", "valid", "wrong", "link", "multi", "fifo", "writable", "owner", "churn"):
    address.unlink(missing_ok=True)
    address.write_text(expected)
    calls = []
    def replace(fd):
        calls.append(fd)
        if case == "owner":
            info = list(original(fd))
            info[4] += 1
            return os.stat_result(info)
        if len(calls) == 1 or case == "churn":
            address.unlink()
            if case == "link":
                address.symlink_to(other)
            elif case == "multi":
                os.link(other, address)
            elif case == "fifo":
                os.mkfifo(address)
            elif case != "gone":
                address.write_text("127.0.0.1:9445" if case == "wrong" else expected)
                if case == "writable":
                    address.chmod(0o666)
        return original(fd)
    with patch.object(os, "fstat", replace):
        try:
            ns["validate_address"](address)
        except (SystemExit, OSError):
            assert case not in ("gone", "valid"), case
        else:
            assert case in ("gone", "valid"), case
    assert 1 <= len(calls) <= 2, case
    if case in ("valid", "churn", "wrong", "multi", "fifo", "writable"):
        assert len(calls) == 2, case
address.unlink()
other.unlink()
PYADDR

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
reject "$dest" server start --dev-factory-reads
reject "$dest" server start --direct --direct=false --dev-verified-codex
reject "$dest" server start --direct --dev-exact-claude --dev-exact-claude
(
    export CODEX_AUTH=sentinel OPENAI_API_KEY=sentinel CLAUDE_CODE_OAUTH_TOKEN=sentinel
    export BRIDGECTL_FACTORY_SOCKET=sentinel BRIDGECTL_FACTORY_READ_V1=1
    export BRIDGECTL_VERIFIED_CODEX_APPROVALS=1 BRIDGECTL_CLAUDE_EXACT_APPROVALS=1
    plain="<$repo/bin/bridgectl><unset><server><start><--direct>"
    [[ $("$dest" server start --direct) == "$plain" ]]
    [[ $("$dest" server start --direct -- --dev-factory-reads) == "$plain<--><--dev-factory-reads>" ]]
    [[ $("$dest" server start --direct --dev-factory-reads) == "[BRIDGECTL_FACTORY_READ_V1]$plain" ]]
    export BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS=1
    [[ $("$dest" server start --direct --dev-verified-codex --dev-exact-claude) == "[BRIDGECTL_VERIFIED_CODEX_APPROVALS][BRIDGECTL_CLAUDE_EXACT_APPROVALS]$plain" ]]
)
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
