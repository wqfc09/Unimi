package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/stream"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/face"
	"github.com/wqfc09/unimi/core/core/feed"
	"github.com/wqfc09/unimi/core/core/framing/httpjson"
	"github.com/wqfc09/unimi/core/core/framing/sse"
	"github.com/wqfc09/unimi/web"
)

// 客户端面（0097）：浏览器、外部 MCP 客户端与本机 Agent 都连这里。
// 只听回环；对外由 nginx 或 Cloudflare 终结 HTTPS。

const (
	sessionCookie   = "unimi_session"
	sessionLifetime = 30 * 24 * time.Hour // 07-entry：浏览器登录会话 30 天
	setupLinkTTL    = 10 * time.Minute
	feedPoll        = time.Second
)

// clientFace 持有客户端面各路由共用的依赖。
type clientFace struct {
	nodes     *nodeChannels
	restore   *workspaceRestore
	terminals *workspaceTerminals
	chatOAuth *chatOAuth
	node      string
	tokens    *authz.Tokens
	call      func(context.Context, op.Request) op.Result
	feed      *feed.Feed
	links     *setupLinks
	authority string // 监听地址 host:port
	public    *url.URL
	// closing 在服务器开始关闭时关闭，使长连接的事件流及时退出、不拖住 Shutdown。
	closing <-chan struct{}
}

// newClientFace 的 base 是客户端面的对外地址：设置了 public_url 时为它，否则为 http://监听地址。
func newClientFace(node string, tokens *authz.Tokens, call func(context.Context, op.Request) op.Result, events *feed.Feed, links *setupLinks, authority, base string, closing <-chan struct{}) (*clientFace, error) {
	c := &clientFace{node: node, tokens: tokens, call: call, feed: events, links: links, authority: authority, closing: closing}
	if publicURL := base; publicURL != "" && publicURL != "http://"+authority {
		parsed, err := url.Parse(publicURL)
		if err != nil {
			return nil, err
		}
		c.public = parsed
	}
	return c, nil
}

// mount 把客户端面的全部路由挂到 face 路由表；mcp 与 oauth 可以为 nil。
func (c *clientFace) mount(mux *face.Mux, mcpHandler, oauthAPI http.Handler) error {
	authorize := oauthUIHandler()
	if c.chatOAuth != nil {
		authorize = http.HandlerFunc(c.chatAuthorization)
	}
	routes := []struct {
		pattern string
		framing face.Framing
		handler http.Handler
	}{
		{"GET /api/workspaces", face.HTTPJSON, http.HandlerFunc(c.workspaceDirectory)},
		{"POST /api/workspaces/invoke", face.HTTPJSON, http.HandlerFunc(c.workspaceInvoke)},
		{"POST /api/workspaces/transfer", face.HTTPJSON, http.HandlerFunc(c.transferFile)},
		{"POST /api/workspaces/restore", face.HTTPJSON, http.HandlerFunc(c.restoreFile)},
		{"GET /api/session", face.HTTPJSON, http.HandlerFunc(c.session)},
		{"GET /api/oauth/grants", face.HTTPJSON, http.HandlerFunc(c.chatGrants)},
		{"POST /api/oauth/grants/revoke", face.HTTPJSON, http.HandlerFunc(c.revokeChatGrant)},
		{"POST /api/invoke", face.HTTPJSON, http.HandlerFunc(c.invoke)},
		{"POST /api/logout", face.HTTPJSON, http.HandlerFunc(c.logout)},
		{"GET /api/events", face.SSE, http.HandlerFunc(c.events)},
		{"/api/", face.HTTPJSON, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpjson.WriteTransportError(w, http.StatusNotFound, errs.New(errs.NotFound, "api_route_not_found", "没有这个接口"))
		})},
		{"GET /setup", face.Static, http.HandlerFunc(c.setup)},
		{"GET /oauth", face.Static, oauthUIHandler()},
		{"GET /oauth/", face.Static, oauthUIHandler()},
		{"GET /oauth/authorize", face.Static, authorize},
		{"POST /oauth/authorize", face.HTTPJSON, authorize},
		{"/", face.Static, web.Handler()},
	}
	if c.terminals != nil {
		if err := mux.MountFunc("POST /api/workspaces/terminal/ticket", face.HTTPJSON, c.workspaceTerminalTicket); err != nil {
			return err
		}
		if err := mux.MountFunc("GET /api/workspaces/terminal/ws", face.TerminalWS, c.workspaceTerminalWS); err != nil {
			return err
		}
	}
	if mcpHandler != nil {
		routes = append(routes, struct {
			pattern string
			framing face.Framing
			handler http.Handler
		}{"/mcp", face.MCPStreamable, mcpHandler})
	}
	for _, route := range routes {
		if err := mux.Mount(route.pattern, route.framing, route.handler); err != nil {
			return err
		}
	}
	if c.chatOAuth != nil {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !c.requireHost(w, r) {
				return
			}
			c.chatOAuth.server.HTTPHandler().ServeHTTP(w, r)
		})
		for _, route := range []string{"GET /.well-known/oauth-protected-resource/mcp", "GET /.well-known/oauth-protected-resource"} {
			if err := mux.Mount(route, face.HTTPJSON, http.HandlerFunc(c.chatResourceMetadata)); err != nil {
				return err
			}
		}
		if err := mux.Mount("POST /oauth/register", face.HTTPJSON, handler); err != nil {
			return err
		}
		oauthAPI = handler
	}
	return registerOAuthHandler(mux, oauthAPI)
}

// securityHeaders 对客户端面全部响应生效。CSP connect-src 'self'：页面内任何代码
// （含同源插件 JS）只能连回 Unimi 自己（frontend-design-plan 第 6 节）。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// authenticate 只接受 Authorization: Bearer 或会话 cookie；两者都指向 authz_token。
// cookie 认证的写请求必须同源（SameSite=Strict 之外再核 Origin / Sec-Fetch-Site）。
func (c *clientFace) authenticate(r *http.Request) (authz.Principal, *errs.Error) {
	var key string
	viaCookie := false
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		fields := strings.Fields(values[0])
		if len(values) != 1 || len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
			return authz.Principal{}, errs.New(errs.PermissionDenied, "authorization_invalid", "Authorization 头格式无效")
		}
		key = fields[1]
	} else if cookie, err := r.Cookie(sessionCookie); err == nil {
		key, viaCookie = cookie.Value, true
	}
	if key == "" {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "login_required", "需要登录").With("next", "unimi client login-link")
	}
	if viaCookie && r.Method != http.MethodGet && r.Method != http.MethodHead && !c.sameOrigin(r) {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "cross_origin_rejected", "拒绝跨站请求")
	}
	principal, err := c.tokens.Authenticate(r.Context(), key)
	if err != nil {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "session_invalid_or_expired", "会话无效或已过期，请重新登录")
	}
	if kind, _, err := ids.Parse(principal.ID); err != nil || kind != ids.KindPrincipal {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "invalid_principal", "认证入口未提供合法用户身份")
	}
	return principal, nil
}

func (c *clientFace) sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return c.allowedOrigin(parsed)
}

// allowedHost 接受监听地址本身与 public_url 的主机；反代须透传 Host（proxy_set_header Host $host）。
func (c *clientFace) allowedHost(host string) bool {
	return host == c.authority || c.public != nil && host == c.public.Host
}

func (c *clientFace) allowedOrigin(origin *url.URL) bool {
	if origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return false
	}
	if origin.Scheme == "http" && origin.Host == c.authority {
		return true
	}
	return c.public != nil && origin.Scheme == c.public.Scheme && origin.Host == c.public.Host
}

func (c *clientFace) requireHost(w http.ResponseWriter, r *http.Request) bool {
	if !c.allowedHost(r.Host) {
		httpjson.WriteTransportError(w, http.StatusMisdirectedRequest, errs.New(errs.PermissionDenied, "host_rejected", "请求的主机名不是本节点的客户端面"))
		return false
	}
	return true
}

func (c *clientFace) session(w http.ResponseWriter, r *http.Request) {
	if !c.requireHost(w, r) {
		return
	}
	principal, failure := c.authenticate(r)
	if failure != nil {
		httpjson.WriteTransportError(w, http.StatusUnauthorized, failure)
		return
	}
	meta, err := c.tokens.Metadata(authz.WithPrincipal(r.Context(), principal), principal)
	if err != nil {
		httpjson.WriteTransportError(w, http.StatusUnauthorized, errs.Normalize(err))
		return
	}
	httpjson.WriteResult(w, op.Result{Data: map[string]any{
		"node": c.node, "principal": principal.ID, "client": principal.Client, "label": meta.Label,
		"owner": principal.Access.Owner, "read_only": principal.Access.ReadOnly, "expires_at": meta.ExpiresAt,
	}}, httpjson.StatusAlwaysOK)
}

// invoke 返回完整的 op.Result；操作错误一律 200 + error（frontend-design-plan 4.1）。
func (c *clientFace) invoke(w http.ResponseWriter, r *http.Request) {
	if !c.requireHost(w, r) {
		return
	}
	principal, failure := c.authenticate(r)
	if failure != nil {
		httpjson.WriteTransportError(w, http.StatusUnauthorized, failure)
		return
	}
	if mediaType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(mediaType) != "application/json" {
		httpjson.WriteTransportError(w, http.StatusUnsupportedMediaType, errs.New(errs.InvalidInput, "json_required", "请求须为 application/json"))
		return
	}
	request, failure := httpjson.DecodeRequest(w, r, httpjson.MaxRequestBytes)
	if failure != nil {
		httpjson.WriteResult(w, op.Result{Err: failure}, httpjson.StatusAlwaysOK)
		return
	}
	ctx := authz.WithPrincipal(r.Context(), principal)
	if cookie, err := r.Cookie(sessionCookie); err == nil && strings.HasPrefix(cookie.Value, "web.") && len(r.Header.Values("Authorization")) == 0 && c.sameOrigin(r) {
		ctx = context.WithValue(ctx, developmentOrigin{}, developmentCaller{browser: true})
	}
	httpjson.WriteResult(w, c.call(ctx, request), httpjson.StatusAlwaysOK)
}

func (c *clientFace) logout(w http.ResponseWriter, r *http.Request) {
	if !c.requireHost(w, r) {
		return
	}
	principal, failure := c.authenticate(r)
	if failure == nil {
		if err := c.tokens.RevokeSelf(authz.WithPrincipal(r.Context(), principal)); err != nil {
			httpjson.WriteResult(w, op.Result{Err: errs.Normalize(err)}, httpjson.StatusAlwaysOK)
			return
		}
	}
	http.SetCookie(w, c.cookie(r, "", -1))
	httpjson.WriteResult(w, op.Result{Data: map[string]any{"logged_out": true}}, httpjson.StatusAlwaysOK)
}

func (c *clientFace) cookie(r *http.Request, value string, maxAge int) *http.Cookie {
	secure := c.public != nil && c.public.Scheme == "https" && r.Host == c.public.Host
	return &http.Cookie{Name: sessionCookie, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode}
}

// setup 用一次性链接换取浏览器会话：链接由本机主人经管理面签发（unimi client login-link），
// 10 分钟内有效、只能用一次。会话本身是一把 30 天的 API key，放在 HttpOnly cookie 中，
// 可在 unimi client list / revoke 中看到并撤销。
func (c *clientFace) setup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !c.allowedHost(r.Host) {
		http.Error(w, "host_rejected", http.StatusMisdirectedRequest)
		return
	}
	issuer, ok := c.links.consume(r.URL.Query().Get("t"), time.Now())
	if !ok {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<!doctype html><meta charset="utf-8"><title>Unimi</title><p>登录链接无效、已使用或已过期。请在本机运行 <code>unimi client login-link</code> 重新获取。</p>`))
		return
	}
	issued, err := c.tokens.IssueBrowser(authz.WithPrincipal(r.Context(), issuer), authz.TokenIssueOptions{
		Label:      "浏览器会话 " + time.Now().UTC().Format("2006-01-02 15:04Z"),
		RunProfile: "default",
		Scopes:     []authz.TokenScope{{Node: c.node, Risk: []op.Risk{op.RiskRead, op.RiskWrite, op.RiskExec}}},
		ExpiresAt:  time.Now().Add(sessionLifetime),
	})
	if err != nil {
		http.Error(w, "session_issue_failed", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, c.cookie(r, issued.Key, int(sessionLifetime/time.Second)))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// events 是浏览器的变更通知流（SSE）。只说明“什么变了”，前端据此使缓存失效后重新读取。
// 当前只对节点主人开放：outbox 还没有归属字段，无法按用户过滤（frontend-design-plan 第 8 节第 3 项）。
func (c *clientFace) events(w http.ResponseWriter, r *http.Request) {
	if !c.requireHost(w, r) {
		return
	}
	principal, failure := c.authenticate(r)
	if failure != nil {
		httpjson.WriteTransportError(w, http.StatusUnauthorized, failure)
		return
	}
	if !principal.Access.Owner {
		httpjson.WriteTransportError(w, http.StatusForbidden, errs.New(errs.PermissionDenied, "events_owner_only", "事件流暂时只对节点主人开放"))
		return
	}
	ctx := r.Context()
	cursor := sse.LastEventID(r)
	reset := false
	if cursor != "" {
		if _, err := c.feed.After(ctx, cursor, 1); err != nil {
			reset, cursor = true, ""
		}
	}
	if cursor == "" {
		head, err := c.feed.Head(ctx)
		if err != nil {
			httpjson.WriteTransportError(w, http.StatusServiceUnavailable, errs.Wrap(err, errs.Unavailable, "events_unavailable", "事件流暂不可用"))
			return
		}
		cursor = head
	}
	out, err := sse.Open(w, r)
	if err != nil {
		return
	}
	first := stream.Ready
	if reset {
		first = stream.Reset
	}
	if out.Send(sse.Event{ID: cursor, Type: first, Data: mustJSON(stream.Event{Cursor: cursor, Type: first}), Retry: 3 * time.Second}) != nil {
		return
	}
	poll := time.NewTicker(feedPoll)
	defer poll.Stop()
	heartbeat := time.NewTicker(sse.Heartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closing:
			return
		case <-heartbeat.C:
			// 会话被撤销或过期后停止推送；浏览器重连时会得到 401。
			if _, failure := c.authenticate(r); failure != nil {
				return
			}
			if out.Comment("ping") != nil {
				return
			}
		case <-poll.C:
			events, err := c.feed.After(ctx, cursor, 200)
			if err != nil {
				head, headErr := c.feed.Head(ctx)
				if headErr != nil {
					return
				}
				cursor = head
				if out.Send(sse.Event{ID: cursor, Type: stream.Reset, Data: mustJSON(stream.Event{Cursor: cursor, Type: stream.Reset})}) != nil {
					return
				}
				continue
			}
			for _, event := range events {
				if out.Send(sse.Event{ID: event.Cursor, Data: mustJSON(event)}) != nil {
					return
				}
				cursor = event.Cursor
			}
		}
	}
}

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		return []byte(`{}`)
	}
	return data
}

// setupLinks 保存一次性登录链接；只存哈希，进程重启即全部失效。
type setupLinks struct {
	mu      sync.Mutex
	pending map[string]setupLink
}

type setupLink struct {
	issuer  authz.Principal
	expires time.Time
}

func newSetupLinks() *setupLinks { return &setupLinks{pending: map[string]setupLink{}} }

func (s *setupLinks) issue(issuer authz.Principal, now time.Time) (string, time.Time, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", time.Time{}, errs.New(errs.Unavailable, "random_unavailable", "无法生成登录链接")
	}
	ticket := base64.RawURLEncoding.EncodeToString(secret)
	expires := now.Add(setupLinkTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, link := range s.pending {
		if now.After(link.expires) {
			delete(s.pending, key)
		}
	}
	s.pending[ticketHash(ticket)] = setupLink{issuer: issuer, expires: expires}
	return ticket, expires, nil
}

func (s *setupLinks) consume(ticket string, now time.Time) (authz.Principal, bool) {
	if ticket == "" {
		return authz.Principal{}, false
	}
	key := ticketHash(ticket)
	s.mu.Lock()
	defer s.mu.Unlock()
	link, ok := s.pending[key]
	delete(s.pending, key)
	if !ok || now.After(link.expires) {
		return authz.Principal{}, false
	}
	return link.issuer, true
}

func ticketHash(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:])
}
