#!/usr/bin/env bash
# Builds BeamWG for Windows (x64 and ARM64) and the installer.
#
#   scripts/build-windows.sh            binaries + installer
#   NO_INSTALLER=1 scripts/build-windows.sh   binaries only (portable zip)
#
# Works on Linux, macOS and Git Bash. Needs Go, curl, unzip and, for the
# installer, NSIS 3 (makensis). Environment:
#   VERSION        version to stamp (default: from the latest v* git tag)
#   WEBVIEW2=1     bundle the WebView2 bootstrapper into the installer
#   WINTUN_ZIP     use a local wintun-0.14.1.zip instead of downloading it
#                  (the checksum is still verified)
#   WINTUN_DIR     use an already unpacked Wintun directory as is
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT=$(pwd)
DIST="$ROOT/dist"
CACHE="$ROOT/build/cache"
mkdir -p "$DIST" "$CACHE"

WINTUN_VERSION=0.14.1
WINTUN_SHA256=07c256185d6ee3652e09fa55c0b673e2624b565e02c4b9091c79ca7d2f24ef51
GOWINRES=github.com/tc-hib/go-winres@v0.3.3

if [[ -z "${VERSION:-}" ]]; then
	VERSION=$(git describe --tags --match 'v[0-9]*' 2>/dev/null | sed 's/^v//') || true
	[[ -n "$VERSION" ]] || VERSION="0.1.0-dev+$(git rev-parse --short HEAD 2>/dev/null || echo local)"
fi
NUMERIC=$(grep -oE '^[0-9]+\.[0-9]+\.[0-9]+' <<<"$VERSION" || echo 0.0.0)
echo "==> BeamWG $VERSION (file version $NUMERIC.0)"

sha256() {
	if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# --- Wintun -----------------------------------------------------------------
wintun="${WINTUN_DIR:-}"
if [[ -z "$wintun" ]]; then
	zip="${WINTUN_ZIP:-$CACHE/wintun-$WINTUN_VERSION.zip}"
	if [[ ! -f "$zip" ]]; then
		echo "==> downloading Wintun $WINTUN_VERSION"
		curl -fsSL --retry 3 -o "$zip.part" "https://www.wintun.net/builds/wintun-$WINTUN_VERSION.zip"
		mv "$zip.part" "$zip"
	fi
	sum=$(sha256 "$zip")
	if [[ "$sum" != "$WINTUN_SHA256" ]]; then
		echo "Wintun checksum mismatch: got $sum, want $WINTUN_SHA256" >&2
		exit 1
	fi
	rm -rf "$CACHE/wintun"
	unzip -q -o "$zip" -d "$CACHE"
	wintun="$CACHE/wintun"
fi
cp "$wintun/LICENSE.txt" "$DIST/wintun-LICENSE.txt"

# --- Resources (icon, manifest, version info) -------------------------------
echo "==> generating Windows resources"
if command -v go-winres >/dev/null; then winres=(go-winres); else winres=(go run "$GOWINRES"); fi
rm -f cmd/beamwg/rsrc_windows_*.syso
(cd packaging/windows && "${winres[@]}" make --in winres.json --out "$ROOT/cmd/beamwg/rsrc" \
	--arch amd64,arm64 --product-version "$NUMERIC.0" --file-version "$NUMERIC.0")
trap 'rm -f "$ROOT"/cmd/beamwg/rsrc_windows_*.syso' EXIT

# --- Binaries ---------------------------------------------------------------
ldflags="-s -w -X github.com/jughodorf/beamwg-vpn/internal/version.Version=$VERSION"
for arch in amd64 arm64; do
	out="$DIST/windows-$arch"
	mkdir -p "$out"
	echo "==> building windows/$arch"
	# beamwg.exe: window, tray and service (no console window).
	GOOS=windows GOARCH=$arch CGO_ENABLED=0 go build -trimpath -ldflags "$ldflags -H windowsgui" -o "$out/beamwg.exe" ./cmd/beamwg
	# beamwg-cli.exe: the same program for the command line.
	GOOS=windows GOARCH=$arch CGO_ENABLED=0 go build -trimpath -ldflags "$ldflags" -o "$out/beamwg-cli.exe" ./cmd/beamwg
	cp "$wintun/bin/$arch/wintun.dll" "$out/wintun.dll"
	cp "$DIST/wintun-LICENSE.txt" "$out/"
	(cd "$out" && rm -f "../BeamWG-$VERSION-windows-$arch.zip" && zip -q -9 "../BeamWG-$VERSION-windows-$arch.zip" beamwg.exe beamwg-cli.exe wintun.dll wintun-LICENSE.txt)
done

# --- Installer --------------------------------------------------------------
if [[ -n "${NO_INSTALLER:-}" ]]; then
	echo "==> done (portable archives in dist/)"
	exit 0
fi
nsis_args=(-V2 "-DVERSION=$VERSION" "-DVERSION_4=$NUMERIC.0" "-DDIST=$DIST")
if [[ -n "${WEBVIEW2:-}" ]]; then
	bootstrapper="$CACHE/MicrosoftEdgeWebview2Setup.exe"
	if [[ ! -f "$bootstrapper" ]]; then
		echo "==> downloading the WebView2 bootstrapper"
		curl -fsSL --retry 3 -o "$bootstrapper.part" "https://go.microsoft.com/fwlink/p/?LinkId=2124703"
		mv "$bootstrapper.part" "$bootstrapper"
	fi
	nsis_args+=("-DWEBVIEW2_BOOTSTRAPPER=$bootstrapper")
fi
echo "==> building the installer"
makensis "${nsis_args[@]}" packaging/windows/installer.nsi
echo "==> $DIST/BeamWG-Setup-$VERSION.exe"
