#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
VERSION="${VERSION:-}"
ARCH="${ARCH:-amd64}"
OUTPUT_DIR="${OUTPUT_DIR:-$ROOT_DIR/dist/deb}"
PACKAGE_NAME="bridgectl"
PKG_ROOT="$(mktemp -d)"
: "${GOCACHE:=/tmp/bridgectl-go-build}"
: "${GOFLAGS:=-buildvcs=false}"

export GOCACHE
export GOFLAGS

cleanup() {
  rm -rf "$PKG_ROOT"
}

trap cleanup EXIT

if [[ -z "$VERSION" ]]; then
  echo "build-deb: VERSION is required" >&2
  exit 1
fi

if ! command -v dpkg-deb >/dev/null 2>&1; then
  echo "build-deb: dpkg-deb is required" >&2
  exit 1
fi

mkdir -p "$OUTPUT_DIR"

mkdir -p "$ROOT_DIR/bin"
LDFLAGS="-X main.version=${VERSION}"
GOARCH="$ARCH" go build -ldflags "$LDFLAGS" -o "$ROOT_DIR/bin/bridge-ca" ./cmd/bridge-ca
GOARCH="$ARCH" go build -ldflags "$LDFLAGS" -o "$ROOT_DIR/bin/bridgectl" ./cmd/bridgectl

mkdir -p \
  "$PKG_ROOT/DEBIAN" \
  "$PKG_ROOT/usr/bin" \
  "$PKG_ROOT/usr/lib/bridgectl" \
  "$PKG_ROOT/usr/share/bridgectl/provider-runtime" \
  "$PKG_ROOT/usr/share/doc/bridgectl/examples" \
  "$PKG_ROOT/etc/bridgectl" \
  "$PKG_ROOT/usr/lib/systemd/user"

# Binaries
install -m 0755 "$ROOT_DIR/bin/bridge-ca" "$PKG_ROOT/usr/bin/bridge-ca"
install -m 0755 "$ROOT_DIR/bin/bridgectl" "$PKG_ROOT/usr/bin/bridgectl"

# Default config and systemd user unit
install -m 0644 "$ROOT_DIR/packaging/bridge.yaml" \
  "$PKG_ROOT/etc/bridgectl/bridge.yaml"
install -m 0644 "$ROOT_DIR/packaging/bridgectl.user.service" \
  "$PKG_ROOT/usr/lib/systemd/user/bridgectl.service"
# Existing hosts may have bridge.service enabled. Keep it as an alias to the
# same unit so upgrades do not leave a dangling default.target.wants link.
ln -s bridgectl.service "$PKG_ROOT/usr/lib/systemd/user/bridge.service"

# Provider runtime install helper
install -m 0755 "$ROOT_DIR/packaging/install-provider-runtime" \
  "$PKG_ROOT/usr/lib/bridgectl/install-provider-runtime"

# Provider runtime manifest (used by install-provider-runtime)
install -m 0644 "$ROOT_DIR/.nvmrc"              "$PKG_ROOT/usr/share/bridgectl/provider-runtime/.nvmrc"
install -m 0644 "$ROOT_DIR/package.json"        "$PKG_ROOT/usr/share/bridgectl/provider-runtime/package.json"
install -m 0644 "$ROOT_DIR/pnpm-lock.yaml"      "$PKG_ROOT/usr/share/bridgectl/provider-runtime/pnpm-lock.yaml"
install -m 0644 "$ROOT_DIR/pnpm-workspace.yaml" "$PKG_ROOT/usr/share/bridgectl/provider-runtime/pnpm-workspace.yaml"

# Example configs
install -m 0644 "$ROOT_DIR/packaging/examples/bridge-example.yaml" \
  "$PKG_ROOT/usr/share/doc/bridgectl/examples/bridge-example.yaml"

# Debian maintainer scripts
install -m 0755 "$ROOT_DIR/packaging/debian/postinst" "$PKG_ROOT/DEBIAN/postinst"
install -m 0755 "$ROOT_DIR/packaging/debian/prerm"    "$PKG_ROOT/DEBIAN/prerm"

cat >"$PKG_ROOT/DEBIAN/control" <<EOF
Package: $PACKAGE_NAME
Version: $VERSION
Section: admin
Priority: optional
Architecture: $ARCH
Maintainer: Mark Callen <opensource@markcallen.com>
Depends: ca-certificates
Description: AI Agent Bridge
 gRPC server and SDK bridge for supervising AI agent subprocesses inside a
 login session. Installs bridgectl, a default config, and a systemd user unit.
 Enable with: systemctl --user enable --now bridgectl
EOF

dpkg-deb --build --root-owner-group "$PKG_ROOT" "$OUTPUT_DIR/${PACKAGE_NAME}_${VERSION}_${ARCH}.deb"
