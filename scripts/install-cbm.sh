#!/bin/sh
# Download a pinned codebase-memory-mcp release into third_party/.
# Usage: ./scripts/install-cbm.sh [dest-dir]
set -eu

VERSION=v0.12.1
BASE=https://github.com/DeusData/codebase-memory-mcp/releases/download/$VERSION

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
dest=${1:-"$root/third_party/codebase-memory-mcp"}

os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in
	x86_64|amd64) arch=amd64 ;;
	aarch64|arm64) arch=arm64 ;;
	*) echo "install-cbm: unsupported arch: $arch" >&2; exit 1 ;;
esac
case "$os" in
	linux) asset="codebase-memory-mcp-linux-${arch}-portable.tar.gz" ;;
	darwin) asset="codebase-memory-mcp-darwin-${arch}.tar.gz" ;;
	*) echo "install-cbm: unsupported OS: $os (need linux or darwin)" >&2; exit 1 ;;
esac

download() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1"
	else
		echo "install-cbm: need curl or wget" >&2
		exit 1
	fi
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "install-cbm: fetching $asset ($VERSION)"
download "$BASE/$asset" "$tmp/$asset"
download "$BASE/checksums.txt" "$tmp/checksums.txt"

# Only the exact asset name; the UI archives share the same suffix.
want=$(grep "  $asset\$" "$tmp/checksums.txt") || {
	echo "install-cbm: no checksum for $asset in $VERSION checksums.txt" >&2
	exit 1
}
echo "$want" > "$tmp/SHA256SUMS"
if command -v sha256sum >/dev/null 2>&1; then
	(cd "$tmp" && sha256sum -c SHA256SUMS)
elif command -v shasum >/dev/null 2>&1; then
	(cd "$tmp" && shasum -a 256 -c SHA256SUMS)
else
	echo "install-cbm: need sha256sum or shasum" >&2
	exit 1
fi

tar -xzf "$tmp/$asset" -C "$tmp"
if [ ! -f "$tmp/codebase-memory-mcp" ]; then
	echo "install-cbm: archive $asset has no codebase-memory-mcp binary" >&2
	exit 1
fi
mkdir -p "$dest"
mv -f "$tmp/codebase-memory-mcp" "$dest/codebase-memory-mcp"
chmod +x "$dest/codebase-memory-mcp"
echo "install-cbm: installed $dest/codebase-memory-mcp ($VERSION)"
