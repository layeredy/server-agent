#!/usr/bin/env bash
# Usage: bash integrity/prepare.sh v1.2.2 dist integrity-site
set -euo pipefail

version="${1#v}"
assets="$2"
output="$3"
[[ "$version" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]

mkdir -p "$output/server-agent/$version" "$output/server-agent/latest"
(
  cd "$assets"
  sha256sum layeredy-server-agent-linux-{amd64,arm64} \
    layeredy-server-agent-darwin-{amd64,arm64} \
    layeredy-server-agent-windows-{amd64,arm64}.exe
) > "$output/server-agent/$version/SHA256SUMS.tmp"
mv "$output/server-agent/$version/SHA256SUMS.tmp" "$output/server-agent/$version/SHA256SUMS"
cp "$output/server-agent/$version/SHA256SUMS" "$output/server-agent/latest/SHA256SUMS.tmp"
mv "$output/server-agent/latest/SHA256SUMS.tmp" "$output/server-agent/latest/SHA256SUMS"
