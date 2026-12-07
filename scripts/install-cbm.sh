#!/bin/sh
# Install the pinned codebase-memory-mcp (version and sha256 live in
# internal/initproj/cbminstall.go) into <dir>/third_party/codebase-memory-mcp/.
# Usage: ./scripts/install-cbm.sh [dir]   (default: this checkout)
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$root"
exec go run ./cmd/cc install-cbm "${1:-$root}"
