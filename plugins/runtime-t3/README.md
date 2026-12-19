# runtime-t3 Go 代理

`Client` 实现公共 `runtime.Runtime`，构造函数只接收沙箱所有者提供的 `net.Conn` 与令牌。不会启动 Node/Pi、解析原生路径或连接宿主 Agent。注册角色仍由 agent-env 统一负责，本包没有独立插件注册入口。

`New` 校验 extproto 握手中的契约和固定 T3 commit，从已加载 factory 的真实 driver metadata 取得本实例能力。无 driver 时能力为空，fixture 不宣称 Pi；Go 不按 driver 名分支，也不另信 runtime.info 的能力。方法经 `invoke` 提交，`host.result` 取结果。内部 `runtime.events` 以最多 20 秒的长轮询返回统一事件批次，Go 转为 channel。`Events` 首次调用立即校验游标。channel 在失联时关闭，随后 `Inspect` 返回 unavailable；写请求失联返回 unknown_outcome / possible，禁止盲目重发。

本地 socket 验证由 `runtime_test.go` 启动纯测试 Node fixture，工具和模型调用均为零。生产连接须等待 sandbox 的持久服务接入 `agent.sock`。权限 Enforcement 字段原样保留。真实 Pi、权限行为、Hook、Session 和跨重启恢复验收尚未完成。
