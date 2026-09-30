#!/usr/bin/env bash
# Builds BeamWG for Linux (x86-64 and ARM64) into dist/.
#   VERSION   version to stamp (default: from the latest v* git tag)
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT=$(pwd)
DIST="$ROOT/dist"
mkdir -p "$DIST"

if [[ -z "${VERSION:-}" ]]; then
	VERSION=$(git describe --tags --match 'v[0-9]*' 2>/dev/null | sed 's/^v//') || true
	[[ -n "$VERSION" ]] || VERSION="0.1.0-dev+$(git rev-parse --short HEAD 2>/dev/null || echo local)"
fi
ldflags="-s -w -X github.com/jughodorf/beamwg-vpn/internal/version.Version=$VERSION"

for arch in amd64 arm64; do
	name="BeamWG-$VERSION-linux-$arch"
	out="$DIST/$name"
	rm -rf "$out"
	mkdir -p "$out"
	echo "==> building linux/$arch"
	GOOS=linux GOARCH=$arch CGO_ENABLED=0 go build -trimpath -ldflags "$ldflags" -o "$out/beamwg" ./cmd/beamwg
	cp packaging/linux/beamwg.service README.md "$out/"
	tar -C "$DIST" -czf "$DIST/$name.tar.gz" "$name"
	rm -rf "$out"
done
echo "==> done: $(ls "$DIST"/*linux*.tar.gz | xargs -n1 basename | tr '\n' ' ')"
