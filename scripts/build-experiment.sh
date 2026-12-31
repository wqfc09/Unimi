#!/usr/bin/env bash
# 只触发公开主线的云端构建，不上传本地文件。
set -euo pipefail
if [[ $# != 0 ]]; then
  echo '不再接收本机输出目录。运行 bash scripts/build-experiment.sh 触发 GitHub Actions。' >&2
  exit 2
fi
cd "$(dirname "$0")/.."
gh workflow run platform.yml --ref main
