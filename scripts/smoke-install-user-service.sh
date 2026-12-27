#!/usr/bin/env bash
set -euo pipefail

"$(dirname "$0")/require-disposable-ci.sh"

repo_root=$(cd "$(dirname "$0")/.." && pwd)
test_root=$(mktemp -d)
trap 'rm -rf "$test_root"' EXIT

mkdir -p "$test_root/bin"
printf '#!/bin/sh\nexit 0\n' > "$test_root/bin/systemctl"
chmod +x "$test_root/bin/systemctl"

install_service() {
  HOME="$test_root/$1" PATH="$test_root/bin:$PATH" make -C "$repo_root" install-user-service > "$test_root/install.log" 2>&1
}

mkdir -p "$test_root/legacy/.config/systemd/user"
printf 'custom legacy unit\n' > "$test_root/legacy/.config/systemd/user/bridge.service"
if install_service legacy; then
  echo 'regular legacy unit was overwritten' >&2
  exit 1
fi
test ! -e "$test_root/legacy/.config/systemd/user/bridgectl.service"
test "$(cat "$test_root/legacy/.config/systemd/user/bridge.service")" = 'custom legacy unit'

mkdir -p "$test_root/linked/.config/systemd/user"
ln -s custom.service "$test_root/linked/.config/systemd/user/bridge.service"
if install_service linked; then
  echo 'independent linked legacy unit was accepted' >&2
  exit 1
fi
test ! -e "$test_root/linked/.config/systemd/user/bridgectl.service"
test "$(readlink "$test_root/linked/.config/systemd/user/bridge.service")" = 'custom.service'

mkdir -p "$test_root/desktop/.config/systemd/user"
ln -s /dev/null "$test_root/desktop/.config/systemd/user/bridge.service"
printf 'custom canonical unit\n' > "$test_root/desktop/.config/systemd/user/bridgectl.service"
if install_service desktop; then
  echo 'custom canonical unit was overwritten' >&2
  exit 1
fi
test "$(cat "$test_root/desktop/.config/systemd/user/bridgectl.service")" = 'custom canonical unit'

mkdir -p "$test_root/fresh/.config/systemd/user"
install_service fresh
test -f "$test_root/fresh/.config/systemd/user/bridgectl.service"
test "$(readlink "$test_root/fresh/.config/systemd/user/bridge.service")" = 'bridgectl.service'

mkdir -p "$test_root/masked/.config/systemd/user"
ln -s /dev/null "$test_root/masked/.config/systemd/user/bridge.service"
install_service masked
test -f "$test_root/masked/.config/systemd/user/bridgectl.service"
test "$(readlink "$test_root/masked/.config/systemd/user/bridge.service")" = '/dev/null'

echo 'source user-service migration smoke passed'
