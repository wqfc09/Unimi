# external-fake

`plugin.py` 是 Python 标准库 NDJSON 插件，用于测试外部插件 JSON-RPC 生命周期。它不访问网络、模型或用户 Home。

宿主在 `handshake.params.config.state_file` 传入绝对临时文件路径。插件把 `op` 的终态和结果原子写入该文件；重启后再次握手会读取同一文件。`invoke` 先回复 `{ "accepted": true }`，再通过 `host.result` 通知最终结果；重复调用同一 `op` 会复用已保存结果。`status` 查询结果，`cancel` 可立即终结尚未记录的操作。

`reconcile` 对每个 `open` WorkRecord 返回一个 `observations` 项。statefile 中的 `succeeded` / `cancelled` 记录会返回保存的 `data` 或 `error`，并附 `result_record` evidence，引用格式为 `<state_file>#<op>`，`observed_at` 使用 RFC3339 时间。缺失或非终态记录只返回 `state: "unknown"`，不附数据、错误或证据；reconcile 不发送 `host.result` 通知。

握手声明的测试操作为 `fake.echo`，其 `args` 会原样包含在 `data.echo` 中并写入 statefile；测试参数不要放秘密。手动运行时，先在本目录启动 `python3 plugin.py`，再向标准输入发送 JSON-RPC 行；生产插件的工作目录应设成本目录，以解析 Manifest 中的相对命令 `plugin.py`。
