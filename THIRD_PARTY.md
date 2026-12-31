# 第三方来源

| 项目 | 用途 | 版本或声明 |
| --- | --- | --- |
| [T3 Code](https://github.com/pingdotgg/t3code) | Pi 运行桥参考与编排研究，上游工作树独立下载 | MIT，两个源码提交见 [dependencies.lock.json](dependencies.lock.json)，另见 [桥接来源](plugins/runtime-impl/t3-bridge/UPSTREAM.md) |
| [OpenAI MCPFS](https://github.com/openai/mcpfs) | 可选文件系统研究源码，独立下载 | Apache-2.0，保留上游 LICENSE 与 NOTICE |
| [MyGo](https://github.com/egoist/mygo/tree/v0.11.1) | macOS 菜单栏伴生程序，独立构建 | v0.11.1 · [许可声明](desktop/companion/NOTICES.txt) |
| [restic](https://github.com/restic/restic) | 快照工具，另行安装 | BSD-2-Clause |
| @suite-ui/react | Suite UI 项目提供的 React 源码包，经项目所有者授权随 Unimi 公开 | [0.1.0](web/vendor/suite-ui/suite-ui-react-0.1.0.tgz) · [严格索引检查补丁](web/vendor/suite-ui/strict-index.patch) |
| @suite-ui/utils | Suite UI 项目提供的工具源码包，经项目所有者授权随 Unimi 公开 | [0.1.0](web/vendor/suite-ui/suite-ui-utils-0.1.0.tgz) |
| [xterm.js](https://github.com/xtermjs/xterm.js) | 交互终端与尺寸适配 | [MIT 声明](web/public/licenses/xterm.txt) · [addon-fit](web/public/licenses/xterm-addon-fit.txt) |
| [Monaco Editor](https://github.com/microsoft/monaco-editor) | 桌面文本编辑器 | [MIT 声明](web/public/licenses/monaco.txt) · [第三方声明](web/public/licenses/monaco-third-party.txt) |
| [SSHFS](https://github.com/libfuse/sshfs) | 可选只读挂载，由用户单独提供 | [上游许可](https://github.com/libfuse/sshfs/blob/sshfs-3.7.3/COPYING) |
| [rclone](https://github.com/rclone/rclone) | 可选的远程目录读取与仓库传输工具，另行安装 | MIT |
| shadcn/ui | 前端基础组件 | [MIT 声明](web/public/licenses/shadcn-ui.txt) |

Go 模块依赖见各目录的 go.mod 与 go.sum。前端依赖见 web/pnpm-lock.yaml。上述清单标明直接使用或单独拉取的主要来源。
