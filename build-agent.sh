#!/bin/bash
# Builds the agents and signs them. The release key is made on the first run
# and stays outside this folder; see cmd/iwos-sign.
set -euo pipefail
version=$1
export CGO_ENABLED=0
go build -o bin/iwos-sign ./cmd/iwos-sign
key=$(bin/iwos-sign public)
for arch in amd64 arm64; do
  GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version -X main.releaseKey=$key" \
    -o "bin/iwos-agent-linux-$arch" ./cmd/iwos-agent
  bin/iwos-sign sign "$version" "$arch" "bin/iwos-agent-linux-$arch"
done
