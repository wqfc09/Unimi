# Unimi 前端外壳

工作台使用同源 HTTP 和 SSE。参阅[客户端工作台](../handbook/client/workbench.md)。

```sh
pnpm install
pnpm build          # 产物写入 web/build，由 web/embed.go 打包进 Go 二进制
pnpm dev            # 开发服务器，/api /mcp /oauth /setup 转发到 127.0.0.1:17430（UNIMI_CLIENT 可改）
pnpm test           # vitest
```

本机试用：在 `config.toml` 写 `[listen]`（`client = "127.0.0.1:17430"`），启动 `unimi serve`，再运行 `unimi client login-link` 并用浏览器打开给出的链接。未构建前端时，Go 二进制在 `/` 只显示构建说明。

## Suite UI

外壳、工作台和工作区选择使用项目内的 Suite UI 0.1.0，主题入口为 `@suite-ui/react/zinc.css`，沿用现有 React Router 7。使用 Node 26.7.0、pnpm 11.3.0 和 `pnpm install --frozen-lockfile`。两个源码包放在 `vendor/suite-ui/`，升级时一起替换并复查再分发授权。

`strict-index.patch` 只补齐上游已判断长度或索引的数组访问类型，保留本项目的 `noUncheckedIndexedAccess`。升级到兼容版本后移除该补丁和 pnpm-workspace.yaml 中的对应项。
