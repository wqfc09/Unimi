# 组件索引

| 目录 | 维护职责 |
| --- | --- |
| [cmd](../../cmd) · [internal/app](../../internal/app) | 入口命令、服务装配、网页与授权入口 |
| [core/contract](../../core/contract) | 插件公共接口、角色和运行时约束 |
| [core/core](../../core/core) | 身份、工作区、节点连接、操作分发、任务状态 |
| [plugins](../../plugins) | 智能体、环境、存储、文件、身份、工具等实现 |
| [web](../../web) | React 工作台、Suite UI 与 Go 资源嵌入 |
| [schema](../../schema) · [integration](../../integration) | 契约产物与跨模块测试 |
| [scripts](../../scripts) | 本地检查、样例测试和可选上游源码准备 |

仓库使用根、core、plugins 三个 Go 模块，通过 go.work 联合开发。插件只依赖公开契约。Core 不导入具体插件。
