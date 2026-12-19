#!/usr/bin/env bash
# 在 Apple Silicon 上打包原生桌面后端和共用前端。
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ $# -ne 1 || "$1" != /* ]]; then
  echo "用法：bash scripts/build-experiment.sh <绝对输出目录>" >&2
  exit 2
fi
if [[ "$(go env GOHOSTOS)/$(go env GOHOSTARCH)" != darwin/arm64 ]]; then
  echo "macOS 原生桌面构建需要 Apple Silicon、Xcode Command Line Tools 和 CGO。" >&2
  exit 1
fi
pnpm -C web install --frozen-lockfile
pnpm -C web build
test -s web/build/index.html
stage=$(mktemp -d)
trap 'rm -r "$stage"' EXIT
CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -trimpath -o "$stage/unimi-macos-arm64" ./cmd/unimi
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$stage/unimi-linux-amd64" ./cmd/unimi
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o "$stage/unimi-wsl-helper-windows-amd64.exe" ./cmd/unimi-wsl-helper
mkdir -p "$1"
for product in unimi-macos-arm64 unimi-linux-amd64 unimi-wsl-helper-windows-amd64.exe; do
  cp -p "$stage/$product" "$1/$product"
done
