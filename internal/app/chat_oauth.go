package app

import (
	"context"
	"encoding/json"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/oauth"
)

type chatOAuth struct {
	issuer   string
	resource string
	labels   map[string]string
	server   *oauth.PersistentServer
}

func configuredChatOAuth(ctx context.Context, state *store.Store, issuer string, configured []config.MCPClient) (*chatOAuth, error) {
	if len(configured) == 0 {
		return nil, nil
	}
	service := &chatOAuth{issuer: issuer, resource: issuer + "/mcp", labels: map[string]string{}}
	serverConfig := oauth.ServerConfig{Issuer: issuer, Resource: service.resource}
	clients := make([]oauth.Client, 0, len(configured))
	for _, entry := range configured {
		label := entry.Label
		if label == "" {
			label = entry.ID
		}
		service.labels[entry.ID] = label
		if entry.AllowRegistration {
			serverConfig.DynamicRedirectURISets = append(serverConfig.DynamicRedirectURISets, entry.RedirectURIs)
		}
		clients = append(clients, oauth.Client{ID: entry.ID, Label: label, RedirectURIs: entry.RedirectURIs, Scopes: []string{"mcp", "offline_access"}, SecretSHA256: entry.SecretSHA256, AllowRegistration: entry.AllowRegistration})
	}
	var err error
	service.server, err = oauth.NewPersistentServer(ctx, checkoutStore{state: state}, serverConfig, clients)
	if err != nil {
		return nil, err
	}
	return service, nil
}

func (c *clientFace) chatResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if !c.requireHost(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"resource": c.chatOAuth.resource, "resource_name": "Unimi", "authorization_servers": []string{c.chatOAuth.issuer},
		"scopes_supported": []string{"mcp", "offline_access"}, "bearer_methods_supported": []string{"header"},
	})
}

var chatConsentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Unimi · 连接授权</title>
<style>
:root{color-scheme:light dark;--ink:#09090b;--muted:#52525b;--accent:#18181b;--bg:#f4f4f5;--paper:white}
@media(prefers-color-scheme:dark){:root{--ink:#f4f4f5;--muted:#a1a1aa;--accent:#fafafa;--bg:#18181b;--paper:#09090b}}
body{margin:0;background:var(--bg);color:var(--ink);font:16px/1.5 system-ui,sans-serif}
main{max-width:46rem;margin:5vh auto;padding:clamp(16px,4vw,36px);background:var(--paper)}
h1{margin:0;font-size:1.35rem}p{color:var(--muted)}code{display:block;padding:8px 0;border-top:1px solid var(--bg);font:14px/1.45 monospace;overflow-wrap:anywhere}
form{margin-top:24px;display:flex;gap:10px;flex-wrap:wrap}button{font:inherit;cursor:pointer;border:0;padding:10px 16px;border-radius:5px;background:var(--bg);color:inherit}
button:first-child{background:var(--accent);color:var(--paper)}button:focus-visible{outline:3px solid currentColor;outline-offset:3px;outline-color:var(--ink)}
</style><main>
{{if .Redirects}}<h1>核对 Gemini 回调地址</h1>
<p>仅在你刚从 Gemini 添加此节点时批准。请先在本浏览器登录 Unimi 管理账号。</p>
{{range .Redirects}}<code>{{.}}</code>{{end}}
<form method="post"><button name="decision" value="register">批准登记并继续</button><button name="decision" value="reject">拒绝登记</button></form>
{{else}}<h1>授权访问 Unimi</h1><code>{{.Client}}</code>
<p>此客户端将使用你在当前节点已有的工作区与操作权限。{{if .Offline}}它可以在你离开后刷新授权。{{end}}</p>
<form method="post"><button name="decision" value="allow">允许访问</button><button name="decision" value="deny">拒绝</button></form>{{end}}</main></html>`))

var googleReturnPage = template.Must(template.New("google-return").Parse(`<!doctype html>
<html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="0;url={{.}}"><title>返回 Google</title>
<style>body{color-scheme:light dark;background:Canvas;color:CanvasText;margin:10vh auto;max-width:32rem;padding:20px;font:16px/1.6 system-ui}a{display:inline-block;padding:12px 0;color:inherit}</style>
<main>正在返回 Google…<br><a rel="noreferrer" href="{{.}}">继续前往 Google</a></main></html>`))

func (c *clientFace) chatAuthorization(w http.ResponseWriter, r *http.Request) {
	if !c.requireHost(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// 同源表单须保留 Origin，跳往外部回调时仍不发送 Referer。
	w.Header().Set("Referrer-Policy", "same-origin")
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || q.Get("response_type") != "code" {
		http.Error(w, "invalid_request", http.StatusBadRequest)
		return
	}
	for _, values := range q {
		if len(values) != 1 {
			http.Error(w, "invalid_request", http.StatusBadRequest)
			return
		}
	}
	resource := q.Get("resource")
	if _, present := q["resource"]; !present {
		resource = c.chatOAuth.resource
	}
	req := oauth.AuthorizationRequest{ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), State: q.Get("state"), Scope: strings.Fields(q.Get("scope")), CodeChallenge: q.Get("code_challenge"), CodeChallengeMethod: q.Get("code_challenge_method"), Resource: resource}
	pending := c.chatOAuth.server.PendingRedirects(req)
	// 从 Gemini 跨站打开时浏览器不会发送 Strict Cookie，提交审批时再检查管理员会话。
	if pending == nil && c.chatOAuth.server.ValidateAuthorize(req) != nil {
		http.Error(w, "invalid_authorization_request", http.StatusBadRequest)
		return
	}
	target, err := url.Parse(req.RedirectURI)
	if err != nil {
		http.Error(w, "invalid_redirect_uri", http.StatusBadRequest)
		return
	}
	// 允许浏览器跟随已登记的回调；默认页面策略仅允许同源表单。
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self' "+target.Scheme+"://"+target.Host)
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		label := c.chatOAuth.labels[req.ClientID]
		if label == "" {
			label = req.ClientID
		}
		_ = chatConsentPage.Execute(w, struct {
			Client    string
			Offline   bool
			Redirects []string
		}{label, slices.Contains(req.Scope, "offline_access"), pending})
		return
	}
	// 只接受已登录浏览器的同源明确批准，不使用 Bearer 请求冒充浏览器同意。
	if r.Method != http.MethodPost || r.Header.Get("Origin") == "" || !c.sameOrigin(r) || r.Header.Get("Authorization") != "" {
		http.Error(w, "same_origin_consent_required", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || len(r.PostForm["decision"]) != 1 {
		http.Error(w, "invalid_decision", http.StatusBadRequest)
		return
	}
	if pending != nil {
		if _, ok := c.grantOwner(w, r); !ok {
			return
		}
		decision := r.PostForm.Get("decision")
		if decision != "register" && decision != "reject" {
			http.Error(w, "registration_required", http.StatusBadRequest)
			return
		}
		if err := c.chatOAuth.server.ReviewRegistration(r.Context(), req.ClientID, decision == "register"); err != nil {
			http.Error(w, "登记失败或已过期，请重新连接。", http.StatusConflict)
			return
		}
		if decision == "reject" {
			http.Error(w, "已拒绝登记。", http.StatusForbidden)
			return
		}
		http.Redirect(w, r, "/oauth/authorize?"+q.Encode(), http.StatusSeeOther)
		return
	}
	callback := target.Query()
	callback.Set("state", req.State)
	callback.Set("iss", c.chatOAuth.issuer)
	switch r.PostForm.Get("decision") {
	case "deny":
		callback.Set("error", "access_denied")
	case "allow":
		principal, failure := c.authenticate(r)
		if failure != nil || principal.AgentThread != "" {
			http.Error(w, "请先在另一个标签页使用 unimi client login-link 登录，再返回此页授权。", http.StatusUnauthorized)
			return
		}
		issued, err := c.chatOAuth.server.IssueCode(r.Context(), req, principal.ID, principal.Client)
		if err != nil {
			http.Error(w, "authorization_failed", http.StatusBadRequest)
			return
		}
		callback.Set("code", issued.Code)
	default:
		http.Error(w, "invalid_decision", http.StatusBadRequest)
		return
	}
	target.RawQuery = callback.Encode()
	// Google 的回调会继续跳转至另一站点。先结束同源表单提交，再由新页面导航，保留表单来源限制。
	if target.Scheme == "https" && (target.Host == "oauth-redirect.googleusercontent.com" ||
		target.Host == "oauth-redirect-sandbox.googleusercontent.com" || target.Host == "oauth-redirect-test.googleusercontent.com") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		_ = googleReturnPage.Execute(w, target.String())
		return
	}
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
}

// grantOwner 只接受管理浏览器会话。普通工作区 token 无权管理同主体的其他连接。
func (c *clientFace) grantOwner(w http.ResponseWriter, r *http.Request) (authz.Principal, bool) {
	if !c.requireHost(w, r) {
		return authz.Principal{}, false
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" || len(r.Header.Values("Authorization")) != 0 {
		http.Error(w, "browser_login_required", http.StatusUnauthorized)
		return authz.Principal{}, false
	}
	p, failure := c.authenticate(r)
	if failure != nil || !p.Access.Owner || p.AgentThread != "" || p.Access.ReadOnly {
		http.Error(w, "browser_owner_required", http.StatusForbidden)
		return authz.Principal{}, false
	}
	// 会话令牌所绑定的 scope 也必须允许节点级管理，不能将壳层的 cookie 当作权限。
	meta, err := c.tokens.Metadata(authz.WithPrincipal(r.Context(), p), p)
	if err == nil {
		for _, scope := range meta.Scopes {
			if (scope.Node == c.node || scope.Node == "*") && slices.Contains(scope.Risk, op.RiskWrite) {
				return p, true
			}
		}
	}
	http.Error(w, "node_session_required", http.StatusForbidden)
	return authz.Principal{}, false
}

func (c *clientFace) chatGrants(w http.ResponseWriter, r *http.Request) {
	p, ok := c.grantOwner(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	grants := []oauth.GrantSummary{}
	if c.chatOAuth != nil {
		var err error
		grants, err = c.chatOAuth.server.ListGrants(r.Context(), p.ID)
		if err != nil {
			http.Error(w, "oauth_grants_unavailable", http.StatusServiceUnavailable)
			return
		}
		if grants == nil {
			grants = []oauth.GrantSummary{}
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"grants": grants})
}

func (c *clientFace) revokeChatGrant(w http.ResponseWriter, r *http.Request) {
	p, ok := c.grantOwner(w, r)
	if !ok {
		return
	}
	if r.Header.Get("Origin") == "" || !c.sameOrigin(r) {
		http.Error(w, "same_origin_required", http.StatusForbidden)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		http.Error(w, "json_required", http.StatusUnsupportedMediaType)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var in struct {
		ID string `json:"id"`
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil || in.ID == "" || d.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid_request", http.StatusBadRequest)
		return
	}
	if c.chatOAuth != nil {
		if err := c.chatOAuth.server.RevokeGrant(r.Context(), p.ID, in.ID); err != nil {
			if errs.Normalize(err).Code == errs.NotFound {
				http.Error(w, "grant_not_found", http.StatusNotFound)
			} else {
				http.Error(w, "revoke_failed", http.StatusServiceUnavailable)
			}
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
