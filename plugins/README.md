# Unimi 插件与运行时

目录用于组织源码。运行时以插件登记的身份和实际提供的角色为准。可选插件需要在宿主完成装配，清单中存在源码并不保证每个平台都能启用。

| 目录 | 职责 |
| --- | --- |
| [agent](agent/) | 智能体身份、线程与回合、创建者、任务完成及交接 |
| [runtime-agent-env](runtime-agent-env/) | Pi 配置、私有会话目录、模型与 MCP 临时授权 |
| [runtime-t3](runtime-t3/) · [runtime-impl](runtime-impl/) | Go 运行时适配器、Node 桥和固定版本验证工具 |
| [model-magpie](model-magpie/) | 模型路由与短期端点 |
| [filesystem-files](filesystem-files/) | 文件操作、工作区取件与工作副本 |
| [storage-restic](storage-restic/) | 快照、校验、复制和恢复 |
| [collaboration-collab](collaboration-collab/) | 计划、笔记与收件箱 |
| [execution-exec](execution-exec/) · [sandbox](sandbox/) | 本机命令执行、隔离与进程监督 |
| [computer-use](computer-use/) | 按平台能力提供桌面交互 |
| [identity-keynode](identity-keynode/) | 密钥存储、节点授权和秘密引用 |
| [oauth](oauth/) | OAuth 客户端、授权服务器与 MCP 配置适配 |
| [testing-echo](testing-echo/) · [testing-external-fake](testing-external-fake/) · [testing-runtime-fake](testing-runtime-fake/) | 示例与测试替身 |

常规构建不需要下载 T3Code 或 MCPFS。运行时实验条件见[开发与检查](../handbook/operations/local.md)。
