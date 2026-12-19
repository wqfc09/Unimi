# runtime-fake

`runtimefake.Fake` 是仅用于契约测试的 `agent.runtime@1` 替身。它按 `StartTurn` 顺序消费一次性 JSON 脚本，生成固定的事件与状态；不启动 SDK、不执行工具、不读真实 Home，也不保存跨进程状态。

## 脚本格式

通过 `runtimefake.NewFromFile(path)` 加载 UTF-8 JSON：

```json
{
  "scenarios": [
    { "kind": "normal", "text": "回合完成" },
    { "kind": "approval", "prompt": "是否允许写入？", "text": "获批后继续" },
    { "kind": "usage_limit", "reset_at": "2030-01-01T12:00:00Z" },
    { "kind": "background_pending", "text": "回合结束后仍有后台工作" }
  ]
}
```

`kind` 支持 `normal`、`approval`、`usage_limit`、`background_pending`。审批选项 ID 固定为 `allow_once` 和 `deny`；成功回答后回合完成，拒绝后回合进入 `interrupted`。`usage_limit.reset_at` 必须是 RFC3339 时间。脚本用完后，`StartTurn` 返回 `precondition / script_exhausted`。

## 能力边界

替身声明线程读取、单进程多线程、审批请求和后台 pending 状态；不声明原生权限模式、分叉、回滚、插话、中断、子 Agent、Hook、会话搬运或真实用量。`StartThread` 只接受空 `Policy.Mode`；任何非空模式都会被拒绝。空模式只适用于这个不执行代码的测试替身，不代表权限配置。

`Events` 返回调用时刻的有限事件快照并关闭 channel。要读取后续事件（例如 `Respond` 后的事件），用最后一个 `Cursor` 再调用一次。后台 pending 会让线程保持 `running`，直到测试调用 `EndThread`。
