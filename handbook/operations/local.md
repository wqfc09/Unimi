# 本地开发与检查

建议在 macOS 或 Linux 使用 Go 1.26.2、Node.js 26.7.0、pnpm 11.3.0。仓库根运行以下命令。

```sh
pnpm -C web install --frozen-lockfile
pnpm -C web test
pnpm -C web build
go build -o ./bin/unimi ./cmd/unimi
```

使用单独的临时 Home 和工作区。以下样例输出的临时目录仅供本次试用。

```sh
sample="$(mktemp -d)"
mkdir "$sample/workspace"
printf '%s\n' "$sample"
./bin/unimi --home "$sample/home" serve --workspace "$sample/workspace"
```

在另一个终端用上一步的实际 Home 运行 `./bin/unimi --home <Home> hub overview`。客户端面需要配置监听，参考 [config.example.toml](../../config.example.toml)。运行数据保存在仓库外。请勿上传登录链接、令牌或仓库密码。

`scripts/check.sh` 会运行 Go 构建、契约校验、测试与 lint。按 [CI](../../.github/workflows/ci.yml) 中的版本安装本地检查工具。运行 `python3 scripts/prepare-sources.py t3code-orchestration mcpfs` 可选取编排与文件系统参考源码，常规 Go 构建不需要它们。

## 检查范围

本机可用 `GOBIN="$PWD/.tools/bin" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0` 安装锁定版本的检查工具。运行 `./scripts/check.sh` 验证格式、依赖方向、协议生成物、编译、vet、竞态和 lint。仓库内只需保留 web/build/.keep 即可编译未打包前端的命令行版本，Web 版本需先生成前端。

用 `python3 scripts/smoke_local.py ./bin/unimi` 在临时目录中执行本机命令行示例。配对实验必须单独指定测试 Home。不要把运行目录放在源码树中。

## 可选实验

- `scripts/prepare-sources.py` 读取 [dependencies.lock.json](../../dependencies.lock.json) 下载指定上游。现有工作树只核对提交，不自动替换。
- [T3 桥来源](../../plugins/runtime-impl/t3-bridge/UPSTREAM.md)说明运行桥使用的固定版本。新版编排源码供单独研究。两个版本的运行要求和验收结果分开记录。
- `plugins/runtime-impl/t3-probe/` 包含本机驱动探针。带真实模型的探针可能连接已配置的模型服务并产生费用。常规检查不会主动运行这些探针。
- `scripts/build-experiment.sh` 需要 Apple Silicon 开发环境，生成本机、Linux 和 Windows WSL 辅助程序的实验产物。Windows 辅助程序只用于 WSL。
