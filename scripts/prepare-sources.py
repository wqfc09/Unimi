"""按仓库锁文件准备上游源码，保留已有工作树和本地修改。"""

import json
from pathlib import Path
import subprocess
import sys

root = Path(__file__).resolve().parents[1]
sources = json.loads((root / "dependencies.lock.json").read_text(encoding="utf-8"))["sources"]
selected = set(sys.argv[1:])
unknown = selected.difference(entry["name"] for entry in sources)
if unknown:
    sys.exit(f"未知源码：{', '.join(sorted(unknown))}")

for entry in sources:
    if selected and entry["name"] not in selected:
        continue
    path = root / entry["path"]
    commit = entry["commit"]
    git = ["git", "-C", str(path)]
    if not path.exists():
        path.mkdir(parents=True)
        subprocess.run([*git, "init", "--quiet"], check=True)
        subprocess.run([*git, "remote", "add", "origin", entry["url"]], check=True)
        subprocess.run([*git, "fetch", "--depth=1", "origin", commit], check=True)
        subprocess.run([*git, "checkout", "--detach", "FETCH_HEAD"], check=True)
    if not (path / ".git").exists():
        sys.exit(f"{path} 已存在且不是独立的 Git 工作树")
    current = subprocess.check_output([*git, "rev-parse", "HEAD"], text=True).strip()
    if current != commit:
        sys.exit(f"{path} 当前为 {current}，锁定为 {commit}，已有目录保持原样")
    print(entry["name"], current)
