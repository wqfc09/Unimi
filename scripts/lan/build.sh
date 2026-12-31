#!/usr/bin/env bash
# 每个平台独立压缩包。输出到新的绝对路径，保留既有包和开发现场。
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
[[ $# -ge 1 && $# -le 2 && $1 == /* ]] || { echo 'bash scripts/lan/build.sh /absolute/new-folder [mac|x64|arm64|all]' >&2; exit 2; }
target=${2:-all}
case "$target" in mac|x64|arm64|all) ;; *) echo "未知平台 $target" >&2; exit 2;; esac
out=$1
mkdir "$out"
stage=$(mktemp -d)
trap 'rm -r "$stage"' EXIT
build() {
  local os=$1 arch=$2 dir="$stage/$3"
  mkdir -p "$dir/bin"
  printf '%s-%s\n' "$os" "$arch" > "$dir/platform.txt"
  cp scripts/lan/lan.py "$dir/"
  cp handbook/client/windows-wsl.md "$dir/README.md"
  if [[ -n ${GITHUB_SHA:-} ]]; then
    printf '%s\n' "$GITHUB_SHA" > "$dir/REVISION"
  fi
  for name in unimi unimifs unimissh; do
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -mod=readonly -trimpath -buildvcs=false -ldflags='-s -w' -o "$dir/bin/$name" "./cmd/$name"
  done
  if [[ $os == linux ]]; then
    CGO_ENABLED=0 GOOS=windows GOARCH="$arch" go build -mod=readonly -trimpath -buildvcs=false -ldflags='-s -w' -o "$dir/unimi-wsl-helper.exe" ./cmd/unimi-wsl-helper
    (cd desktop/companion && GOWORK=off GOTOOLCHAIN=go1.27.3 CGO_ENABLED=0 GOOS=windows GOARCH="$arch" go build -mod=readonly -trimpath -buildvcs=false -ldflags='-H=windowsgui -s -w' -o "$dir/UnimiTray.exe" .)
    cp desktop/companion/NOTICES.txt scripts/lan/Start-Unimi.ps1 "$dir/"
  fi
  if [[ $os == darwin && $(uname -s) == Darwin ]]; then
    sh desktop/companion/build-macos.sh "$dir/Unimi.app"
  fi
  cp LICENSE THIRD_PARTY.md "$dir/"
  (cd "$stage" && zip -q -r "$out/$3.zip" "$3")
}
if [[ $target == all || $target == mac ]]; then build darwin arm64 Unimi-LAN-Mac-arm64; fi
if [[ $target == all || $target == x64 ]]; then build linux amd64 Unimi-WSL-Windows-x64; fi
if [[ $target == all || $target == arm64 ]]; then build linux arm64 Unimi-WSL-Windows-arm64; fi
