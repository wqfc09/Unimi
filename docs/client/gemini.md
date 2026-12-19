# Gemini 网页个人自定义应用

[个人网页帮助](https://support.google.com/gemini/answer/17209137?hl=en)列出的条件是美国、英语、个人账号、年满 18 岁并开启历史记录。网页在 Settings → Connected Apps → Custom apps 添加。此处由 Google 主动连接 Unimi，服务器无需配置 Gemini API key、Magpie 模型或本机 agy。

以[快速开始](../../README.md)的空插件配置为基础，在 `[listen]` 下设置 `public_url = "https://unimi.example.com"`，替换为实际域名并添加下方客户端配置，然后重启节点。授权成功后该应用继承当前浏览器身份可访问的工作区与操作，首次验收请勿使用包含真实文件或命令能力的节点。

1. 用单独的测试 Home 和空工作区，启用回环客户端面，设置 HTTPS 的 `public_url`。仅发布需要的客户端路由，保持节点端口和本地管理接口私有。反代保留 Host 和 Authorization，避免给机器请求返回网页登录页。授权同意页仍需用户本人登录 Unimi。
2. 从外部确认未认证的 `POST /mcp` 返回 401 和资源元数据地址。读取 `/.well-known/oauth-protected-resource/mcp` 与 `/.well-known/oauth-authorization-server`，核对 resource、issuer 和授权、换令牌地址均指向对外 HTTPS 域名。启用动态注册后应能发现 `/oauth/register`。
3. [Google 授权文档](https://developers.google.com/connected-apps/mcp/oauth)列出生产、sandbox、test 三个域名，各有 /r/、/a/ 两种路径。[控制台排错说明](https://developers.google.com/connected-apps/gpc/troubleshooting)要求核对应用专属的六个地址。个人网页自定义连接的后缀须以实际请求为准，不能由 MCP 域名推算。不要使用通配符或照抄测试值。控制台的回调地址仅适用于在那里登记的应用。
4. 个人自定义应用推荐以下配置，替换原有的同名登记。只对 ID 为 gemini、允许注册且省略密钥和回调列表的模板启用审批。

   ```toml
   [[mcp_clients]]
   id = "gemini"
   label = "Gemini"
   allow_registration = true
   ```

   Google 后台执行动态客户端注册（DCR），取得临时客户端凭据。Unimi 仅在内存保留待审记录，最多 64 条，10 分钟有效，重启后丢弃。只接收上述三个域名中路径符合 /r/ 或 /a/ 且应用标识相同的个人连接（user_bound_custom-mcp- 前缀）。Google 调整命名时需重新核对。浏览器打开 /oauth/authorize 后，先核对全部回调。仅节点管理浏览器可批准登记。批准后精确地址存入已有客户端表，浏览器自动回到同一授权请求，再由用户决定是否授权。拒绝登记时不会跳转至未获批的地址。

   已知精确地址时可继续填写 redirect_uris，提交的所有地址都须属于同一个模板。手工配置可在 Advanced features 填入预登记客户端 ID 和密钥，服务端仅存摘要。两种方式都要求 S256 PKCE。
5. 在同一浏览器中通过一次性登录链接登录测试节点，在 Gemini 填入完整的 HTTPS /mcp 地址，核对同意页并批准。首个验收请求可用 “Use Unimi hub_overview and report only the node ID.” 对照本机节点 ID 和实际调用记录。随后撤销该授权，确认原连接无法继续读取。不要分享登录链接、授权码或令牌。

本地运行 `go test ./internal/app -run '^TestChatMCPViaOAuthOverConfiguredClientFace$' -count=1 -v`。测试以本地 HTTPS 反代访问真实节点，检查 Secure Cookie 与公开地址。Gemini_web 用虚构回调模拟[个人连接公开记录](https://github.com/BerriAI/litellm/issues/46640)中的六地址注册、授权码与刷新授权、表单客户端认证，并用刷新后的令牌发现和调用工具。该记录只作为测试输入，Google 可能调整字段。测试不会跟随 Google 回调。真实网页的首次登记、实际 scope、令牌刷新及工具可见性仍须线上确认。
