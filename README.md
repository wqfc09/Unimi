# Unimi

Unimi 是一个面向个人工作区的多节点智能体运行与协作系统。用命令行或网页查看任务，通过 MCP 把已授权的操作交给外部客户端，把工作区文件和历史快照留在自己管理的节点上。

**Alpha 开发版**。建议先用独立的 Home 和空工作目录试运行。首版面向单属主使用。完整的跨机智能体编排、管家故障接管、Windows 原生节点和内置 SSH 仍在设计或验证中。

[文档索引](handbook/README.md) · [工作区与节点](handbook/architecture/workspace.md) · [Gemini 接入](handbook/client/gemini.md) · [贡献指南](CONTRIBUTING.md)

## 在本机运行

使用 macOS 或 Linux，准备 Go 1.26.2、Node.js 26.7.0 和 pnpm 11.3.0。在仓库根目录运行以下命令。此示例只开放本机回环客户端入口，关闭节点网络监听和可选插件。

```sh
pnpm -C web install --frozen-lockfile
pnpm -C web build
go build -o ./bin/unimi ./cmd/unimi
home="$(mktemp -d /tmp/unimi.XXXXXXXX)"
printf 'Home = %s\n' "$home"
cat > "$home/config.toml" <<'TOML'
[node]
id = "node_local"
profile = "minimal"
listen = "unix"

[plugins]
enabled = []

[listen]
peer = ""
client = "127.0.0.1:17430"
TOML
./bin/unimi --home "$home" serve
```

在第二个终端进入同一仓库，把下方路径替换为第一步输出的 Home。先确认节点编号，再用一次性链接打开管理界面。

```sh
home="/tmp/unimi.XXXXXXXX"
./bin/unimi --home "$home" hub overview
./bin/unimi --home "$home" client login-link
```

首次尝试文件读写请按[本地开发与检查](handbook/operations/local.md)另建工作区。更多插件和监听配置见 [config.example.toml](config.example.toml)。

## 源码导航

| 关注点 | 入口 |
| --- | --- |
| 身份、权限、操作、长任务与恢复 | [Core](core/) · [节点与回执](handbook/architecture/nodes.md) |
| 文件、快照、运行环境、智能体 | [插件](plugins/) · [运行与编排](handbook/architecture/agents.md) |
| 客户端与工具连接 | [工作台](handbook/client/workbench.md) · [Web](web/) |
| 构建、测试与上游源码 | [开发与运维](handbook/operations/local.md) · [组件索引](handbook/components/README.md) |

## 许可

Unimi 采用 [GNU AGPL v3](LICENSE)。随附组件及可选上游来源见 [THIRD_PARTY.md](THIRD_PARTY.md)。
