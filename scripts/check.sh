#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

formatting=$(find cmd core integration internal plugins web -type d \( -name node_modules -o -name build \) -prune -o -name '*.go' -type f -print0 | xargs -0 gofmt -l)
if [[ -n "$formatting" ]]; then
  printf '%s\n' "$formatting"
  exit 1
fi
go run ./core/tools/importcheck
go run ./core/tools/schemagen -check
# 当前产品包括三个 Go module 和嵌入前端。
packages=(./cmd/... ./internal/... ./integration/... ./web/... ./core/... ./plugins/...)
go build "${packages[@]}"
go vet "${packages[@]}"
go test -race "${packages[@]}"
.tools/bin/golangci-lint run "${packages[@]}"
