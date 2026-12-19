# T3 provider 来源

- T3 Code commit：`a09aef3287d29f74e2270fae05ab0cef8202cfa1`。
- 来源：仓库 `.dependencies/t3code`，MIT；prepare 会把上游 LICENSE 一起带入镜像。
- 源码闭包：`packages/contracts`、`packages/provider-core`、`packages/shared`、`packages/provider-pi`。
- Node `26.12.1`、pnpm `12.14.0`、Effect `4.1.2`；Pi SDK/CLI 仍以既有 `t3-probe/package-lock.json` 的 `1.4.0` 为准，本组件不会安装或启动 Pi。
- 安装仅用既有 `t3-probe/t3-pi-pnpm-lock.yaml`，`--frozen-lockfile --ignore-scripts --prod`。不重解析或升级依赖。
- `.work` 为可重建四包镜像，保持上游 provider 源码原样；依赖补丁仅沿用上游锁实际需要的六个 patches。
- 当前无 Unimi provider 源码补丁。权限模式按用户批准统一映射 T3 实际后端能力；client-boundary 标为 provider，native 标为 sdk；OS 沙箱独立强制。Hook/Session 尚未接通，能力保持 false；补丁须放本目录，更新本表并通过对应离线及沙箱用例后再启用。

固定上游实际只将 Pi/OpenCode 拆为 packages；本闭包只含 Pi。Claude/Codex/OpenCode 的真实桥接未实现，握手不列为已支持驱动。
