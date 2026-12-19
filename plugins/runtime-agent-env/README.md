# agent-env MVP

`agent-env` 实现 `agent.env@1` 的 Pi 运行配置与临时能力生命周期。当前固定 T3/Pi、Magpie `group/cheap` 和 High；不实现 Claude、环境包下载/安装或 T3 worker 启动。

宿主必须显式传入固定 `EnvVersion`、`DefaultRoute: "group/cheap"`、`Protocol: "openai.chat"` 或 `"openai.responses"`、私有绝对 `RunRoot` 与 `SessionRoot`，以及按 `MCPRequest.Workspaces` 签发和撤销本线程 Unimi MCP 凭据的两个回调。回调必须将重复撤销视为成功；发生不确定的签发结果时返回 `unknown_outcome`。

`Compose` 校验线程、Agent、节点和 Workspace 标识，先无副作用调用 `sandbox.backend.Probe`，再通过 `model.endpoint.Issue` 签发所选协议的短期端点。它为每个线程在 `<RunRoot>/<thr_...>/pi/models.json` 写只读配置；Pi SDK 会话目录位于 `<SessionRoot>/<node_...>/<agt_...>/<thr_...>`，按身份和节点保留；返回的 `Driver.Files` 与落盘内容相同。模型临时令牌只放入 `Driver.Env["UNIMI_MODEL_API_KEY"]`；MCP 临时授权只放入唯一 `runtime.MCPServer` 的 Authorization Header。两者都不进入文件、数据库或配置哈希。

同一运行与同一请求在端点有效期内复用同一份清单；身份、路由或 Workspace 改变会冲突。端点过期后，重复 `Compose` 返回 `run_endpoint_expired` 并保留现有 Session 目录；当前契约没有运行中的端点刷新通道。仅在 Agent `complete` 确认后调用 `Release`；它先撤销模型和 MCP 能力，再回收临时 Pi 配置目录，私有 SDK Session 历史继续保留。插件 `Close` 不代表 Agent complete，不会撤销活动授权或删除私有 Home。

任一撤销或配置目录回收无法确认时返回错误并保留可重试状态。生产 sandbox 当前 Probe 为不可用，所以生产 `Compose` 会明确返回 `sandbox_unavailable`。包内测试使用只在测试文件里的假角色验证组装、幂等、凭据脱敏和失败回收；测试通过不代表生产沙箱、模型或 T3 worker 已接通。宿主仍需把 Pi 配置目录只读挂入该运行，并把对应身份与节点的 Session 目录限制为该 Agent 可写。

## 租约边界（MVP）

运行端点只有三种合法收敛路径：在有效期内复用同一清单、过期后拒绝继续使用并返回 `run_endpoint_expired`、在 Agent `complete` 或 Core 重启对账时撤销模型与 MCP 能力。当前 `model.endpoint@1` 仅提供 `Issue`/`Revoke`，没有原子 rotate/renew 契约；因此不会用重新 Issue 后再 Revoke 的方式伪造续租，避免误撤销新令牌。长期续租需要 provider 同时提供旧令牌保留、原子替换和失败回滚语义后再接入。
