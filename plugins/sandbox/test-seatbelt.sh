#!/bin/sh
# 验证真实文件/网络隔离与子进程继承；可靠整树监督另行验收。
set -eu
cd "$(dirname "$0")/../.."
exec env GOTOOLCHAIN=go1.26.2 go test -tags sandboxintegration ./plugins/sandbox -run '^TestSeatbeltIsolation$' -v -count=1
