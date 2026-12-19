package app

import (
	"html/template"
	"net/http"
)

// oauthUIHandler is the intentionally small same-origin OAuth UI seam. It
// presents the three MVP pages but does not claim authorization or issue a
// token until the OAuth server and browser session are wired in.
func oauthUIHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			http.Error(w, "method_not_allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = w.Write([]byte(`{"error":"oauth_ui_unavailable","reason":"oauth_authorization_server_not_ready","next_actions":[{"op":"oauth.server.enable"}]}`))
			return
		}
		page := "login"
		switch r.URL.Path {
		case "/oauth/authorize":
			page = "consent"
		case "/oauth/clients":
			page = "clients"
		case "/", "/oauth", "/oauth/login":
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = oauthPageTemplate.Execute(w, struct{ Page string }{Page: page})
	})
}

var oauthPageTemplate = template.Must(template.New("oauth").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Unimi OAuth</title></head><body>
<main><h1>Unimi OAuth</h1>
{{if eq .Page "login"}}<h2>登录</h2><p>请使用已登记的设备密钥登录。浏览器会话尚未接入。</p><p data-state="unavailable">当前状态：OAuth 登录服务尚未启用。</p>
{{else if eq .Page "consent"}}<h2>授权同意</h2><p>这里将显示客户端、主体、Workspace、scope 和有效期。</p><p data-state="unavailable">当前状态：授权服务器尚未接入，未签发任何令牌。</p><form method="post" action="/oauth/authorize"><button type="submit">继续授权</button></form>
{{else}}<h2>已连接客户端</h2><p>这里将显示客户端、scope、到期时间和撤销状态。</p><p data-state="unavailable">当前状态：客户端列表尚未接入。</p>{{end}}
</main></body></html>`))
