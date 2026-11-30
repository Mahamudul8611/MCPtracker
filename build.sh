#!/bin/sh
# Cross-compile MCPTRACKER for every supported device into dist/.
# Needs only Go (https://go.dev/dl). No C compiler required.
set -eu
cd "$(dirname "$0")"
mkdir -p dist
export CGO_ENABLED=0
LDFLAGS="-s -w"

build() { # os arch [goarm] name
  echo "-> $4"
  GOOS=$1 GOARCH=$2 GOARM=${3:-} go build -trimpath -ldflags "$LDFLAGS" -o "dist/$4" .
}

build linux   amd64 ""  mcptracker-linux-amd64        # PCs, laptops, servers
build linux   arm64 ""  mcptracker-linux-arm64        # Pi 3/4/5 (64-bit OS)
build linux   arm   7   mcptracker-linux-armv7        # Pi 2/3/4 (32-bit OS)
build linux   arm   6   mcptracker-linux-armv6        # Pi Zero / Zero W / Pi 1
build windows amd64 ""  mcptracker-windows-amd64.exe
build darwin  arm64 ""  mcptracker-macos-arm64        # Apple Silicon
build darwin  amd64 ""  mcptracker-macos-amd64        # Intel Mac
ls -lh dist
