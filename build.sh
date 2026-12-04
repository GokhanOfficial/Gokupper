#!/usr/bin/env bash
# Static binaries for amd64 and arm64 into ./dist
set -euo pipefail
cd "$(dirname "$0")"
VERSION="${VERSION:-$(git describe --tags --always 2>/dev/null || echo dev)}"
VERSION="${VERSION#v}"
UPDATE_REPO="${UPDATE_REPO:-GokhanOfficial/Gokupper}"
mkdir -p dist
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION -X main.updateRepo=$UPDATE_REPO" \
    -o "dist/gokupper-linux-$arch" .
  echo "built dist/gokupper-linux-$arch"
done
