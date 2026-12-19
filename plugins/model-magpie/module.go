// Package magpie 提供只在本机运行的模型端点代理，长期凭据仅在宿主请求中注入。
package magpie

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/model"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
)

// RouteConfig 仅声明已验证的协议；路由本身仍须出现在上游实时目录中。
type RouteConfig struct {
	ID     string
	Label  string
	Protos []string
}

// Config 保存非秘密配置；上游必须为数字形式的 loopback origin。
type Config struct {
	UpstreamURL string
	SecretRef   string
	// UpstreamAuth 必须明确为 bearer 或 x-api-key，与真实上游的鉴权方式一致。
	UpstreamAuth  string
	ListenAddress string
	Node          string
	Routes        []RouteConfig
	TokenTTL      time.Duration
	MaxRuns       int
}

type grant struct {
	route, proto, path string
	endpoint           model.Endpoint
	ctx                context.Context
	cancel             context.CancelFunc
}

type issuance struct {
	route, proto string
	cancel       context.CancelFunc
	done         chan struct{}
	endpoint     model.Endpoint
	err          error
}

// Module 是 model.endpoint@1 提供者；令牌与运行授权只存在于内存。
type Module struct {
	mu      sync.Mutex
	config  Config
	client  *http.Client
	secrets host.SecretReader
	server  *http.Server
	baseURL string
	ctx     context.Context
	cancel  context.CancelFunc
	runs    map[string]*grant
	tokens  map[string]*grant
	closed  bool
	issuing map[string]*issuance
}

var protocolPaths = map[string]string{"openai.chat": "/chat/completions", "openai.responses": "/responses", "anthropic.messages": "/messages"}
var secretRefPattern = regexp.MustCompile(`^secret://[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

// New 仅校验配置，网络监听与角色登记在 Provision 中完成。
func New(config Config) (*Module, error) {
	upstream, err := url.Parse(config.UpstreamURL)
	if err != nil || upstream == nil || !loopbackOrigin(upstream) {
		return nil, errs.New(errs.InvalidInput, "upstream_not_loopback", "Magpie 上游必须为无路径、查询或凭据的数字 loopback HTTP(S) 地址")
	}
	if !secretRefPattern.MatchString(config.SecretRef) || config.Node == "" {
		return nil, errs.New(errs.InvalidInput, "magpie_config_invalid", "必须提供节点与精确 secret:// 凭据引用")
	}
	if config.UpstreamAuth != "bearer" && config.UpstreamAuth != "x-api-key" {
		return nil, errs.New(errs.InvalidInput, "upstream_auth_invalid", "上游鉴权必须明确指定 bearer 或 x-api-key")
	}
	if config.ListenAddress == "" {
		config.ListenAddress = "127.0.0.1:0"
	}
	address, _, err := net.SplitHostPort(config.ListenAddress)
	ip, parseErr := netip.ParseAddr(address)
	if err != nil || parseErr != nil || !ip.IsLoopback() {
		return nil, errs.New(errs.InvalidInput, "listen_not_loopback", "Unimi 模型代理只能监听数字 loopback 地址")
	}
	if config.TokenTTL == 0 {
		config.TokenTTL = 15 * time.Minute
	}
	if config.TokenTTL < 0 || config.TokenTTL > time.Hour {
		return nil, errs.New(errs.InvalidInput, "token_ttl_invalid", "令牌期限必须大于零且不超过一小时")
	}
	if config.MaxRuns == 0 {
		config.MaxRuns = 128
	}
	if config.MaxRuns < 1 {
		return nil, errs.New(errs.InvalidInput, "run_limit_invalid", "活动运行数量上限必须为正数")
	}
	if len(config.Routes) == 0 {
		return nil, errs.New(errs.InvalidInput, "route_config_required", "必须声明路由支持的已验证协议")
	}
	routes := make([]RouteConfig, 0, len(config.Routes))
	seen := map[string]bool{}
	for _, route := range config.Routes {
		if route.ID == "" || route.ID == "default" || seen[route.ID] || len(route.Protos) == 0 {
			return nil, errs.New(errs.InvalidInput, "route_config_invalid", "路由必须唯一、具有协议，且不能为 default 哨兵")
		}
		seen[route.ID] = true
		protocols := map[string]bool{}
		for _, proto := range route.Protos {
			if protocolPaths[proto] == "" || protocols[proto] {
				return nil, errs.New(errs.InvalidInput, "proto_unsupported", "路由包含不支持或重复的协议")
			}
			protocols[proto] = true
		}
		route.Protos = slices.Clone(route.Protos)
		routes = append(routes, route)
	}
	config.Routes = routes
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 30 * time.Second}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Module{config: config, client: client, runs: map[string]*grant{}, tokens: map[string]*grant{}, issuing: map[string]*issuance{}}, nil
}
func loopbackOrigin(u *url.URL) bool {
	ip, err := netip.ParseAddr(u.Hostname())
	return err == nil && ip.IsLoopback() && (u.Scheme == "http" || u.Scheme == "https") && u.Port() != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" && u.Opaque == ""
}
func (m *Module) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "magpie", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryModel, Tier: manifest.TierL2, Requires: map[string]string{secret.Role: secret.Version}, Provides: map[string]manifest.Provision{model.Role: {Version: model.Version}}, SecretRefs: []string{m.config.SecretRef}}
}
func (m *Module) Provision(ctx context.Context, h host.Host) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.server != nil || m.closed {
		return errs.New(errs.Precondition, "magpie_already_initialized", "模型端点组件已初始化或关闭")
	}
	if h.Secrets() == nil {
		return errs.New(errs.Precondition, "secret_reader_unavailable", "宿主尚未提供声明范围内的秘密读取能力")
	}
	listener, err := net.Listen("tcp", m.config.ListenAddress)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "endpoint_listen_failed", "Unimi 本机模型代理无法监听")
	}
	m.secrets = h.Secrets()
	m.baseURL = "http://" + listener.Addr().String()
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.server = &http.Server{Handler: m, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	if err = h.ProvideRole(model.Role, m); err != nil {
		listener.Close()
		m.cancel()
		m.server = nil
		return err
	}
	go func() {
		if serveErr := m.server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			m.mu.Lock()
			m.closed = true
			m.cancel()
			for _, pending := range m.issuing {
				pending.cancel()
			}
			for _, g := range m.runs {
				g.cancel()
			}
			clear(m.runs)
			clear(m.tokens)
			m.mu.Unlock()
		}
	}()
	return nil
}
func (m *Module) Capabilities() []host.Capability {
	m.mu.Lock()
	defer m.mu.Unlock()
	ready := m.server != nil && !m.closed
	capability := host.Capability{Name: "model.endpoint", Ready: ready}
	if !ready {
		capability.Reason = "not_provisioned"
	}
	return []host.Capability{capability, {Name: "model.served", Ready: false, Reason: "served_evidence_unavailable"}}
}
func (m *Module) Close(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	if m.cancel != nil {
		m.cancel()
	}
	for _, pending := range m.issuing {
		pending.cancel()
	}
	for _, g := range m.runs {
		g.cancel()
	}
	clear(m.runs)
	clear(m.tokens)
	server := m.server
	m.mu.Unlock()
	m.client.CloseIdleConnections()
	if server == nil {
		return nil
	}
	return server.Shutdown(ctx)
}
func (m *Module) Issue(ctx context.Context, run, route, proto string) (model.Endpoint, error) {
	if err := ctx.Err(); err != nil {
		return model.Endpoint{}, err
	}
	if strings.TrimSpace(run) == "" || route == "" || route == "default" {
		return model.Endpoint{}, errs.New(errs.InvalidInput, "endpoint_input_invalid", "签发需要运行 ID 与已解析的路由")
	}
	if protocolPaths[proto] == "" {
		return model.Endpoint{}, errs.New(errs.Unavailable, "proto_unsupported", "此代理没有实现指定协议")
	}
	m.mu.Lock()
	m.prune()
	existing, err := m.existing(run, route, proto)
	if err != nil || existing != nil {
		m.mu.Unlock()
		if existing != nil {
			return *existing, nil
		}
		return model.Endpoint{}, err
	}
	if pending := m.issuing[run]; pending != nil {
		m.mu.Unlock()
		if pending.route != route || pending.proto != proto {
			return model.Endpoint{}, errs.New(errs.Conflict, "run_endpoint_conflict", "同一运行正在签发不同的路由或协议")
		}
		select {
		case <-ctx.Done():
			return model.Endpoint{}, ctx.Err()
		case <-pending.done:
			return pending.endpoint, pending.err
		}
	}
	if len(m.runs)+len(m.issuing) >= m.config.MaxRuns {
		m.mu.Unlock()
		return model.Endpoint{}, errs.New(errs.Unavailable, "endpoint_capacity", "本机临时模型端点已达到运行数量上限")
	}
	issuectx, cancel := context.WithCancel(ctx)
	pending := &issuance{route: route, proto: proto, cancel: cancel, done: make(chan struct{})}
	m.issuing[run] = pending
	m.mu.Unlock()
	routes, issueErr := m.catalog(issuectx)
	supported := false
	for _, candidate := range routes {
		if candidate.ID == route && slices.Contains(candidate.Protos, proto) {
			supported = true
			break
		}
	}
	if issueErr == nil && !supported {
		issueErr = errs.New(errs.Unavailable, "route_unavailable", "实时目录中没有此路由与协议组合")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	defer cancel()
	defer close(pending.done)
	defer delete(m.issuing, run)
	if issuectx.Err() != nil || m.closed {
		issueErr = errs.New(errs.Cancelled, "endpoint_issue_cancelled", "本次运行的模型端点签发已取消")
	}
	if issueErr != nil {
		pending.err = issueErr
		return model.Endpoint{}, issueErr
	}
	token, err := randomValue(32)
	if err != nil {
		pending.err = err
		return model.Endpoint{}, err
	}
	path, err := randomValue(16)
	if err != nil {
		pending.err = err
		return model.Endpoint{}, err
	}
	expires := time.Now().Add(m.config.TokenTTL)
	grantctx, grantCancel := context.WithDeadline(m.ctx, expires)
	endpoint := model.Endpoint{BaseURL: m.baseURL + "/runs/" + path + "/v1", Proto: proto, Token: token, ExpiresAt: expires}
	g := &grant{route: route, proto: proto, path: path, endpoint: endpoint, ctx: grantctx, cancel: grantCancel}
	m.runs[run] = g
	m.tokens[token] = g
	pending.endpoint = endpoint
	return endpoint, nil
}
func (m *Module) existing(run, route, proto string) (*model.Endpoint, error) {
	if m.closed || m.server == nil {
		return nil, errs.New(errs.Precondition, "endpoint_not_running", "本机模型代理尚未运行")
	}
	g := m.runs[run]
	if g == nil {
		return nil, nil
	}
	if g.route != route || g.proto != proto {
		return nil, errs.New(errs.Conflict, "run_endpoint_conflict", "同一运行已有不同的路由或协议授权")
	}
	endpoint := g.endpoint
	return &endpoint, nil
}
func (m *Module) prune() {
	for run, g := range m.runs {
		if !time.Now().Before(g.endpoint.ExpiresAt) {
			g.cancel()
			delete(m.tokens, g.endpoint.Token)
			delete(m.runs, run)
		}
	}
}
func (m *Module) Revoke(ctx context.Context, run string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(run) == "" {
		return errs.New(errs.InvalidInput, "run_required", "撤销需要运行 ID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prune()
	if pending := m.issuing[run]; pending != nil {
		pending.cancel()
	}
	if g := m.runs[run]; g != nil {
		g.cancel()
		delete(m.tokens, g.endpoint.Token)
		delete(m.runs, run)
	}
	return nil
}
func (m *Module) Served(ctx context.Context, _ string, _ time.Time) ([]model.ServedRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errs.New(errs.Unavailable, "served_evidence_unavailable", "标准模型目录不能证明本次实际服务的供应商与模型，尚缺已核实的上游服务记录接口")
}
func randomValue(bytes int) (string, error) {
	value := make([]byte, bytes)
	if _, err := rand.Read(value); err != nil {
		return "", errs.Wrap(err, errs.Internal, "token_generation_failed", "无法生成临时模型令牌")
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

var _ host.Module = (*Module)(nil)
var _ model.Endpoints = (*Module)(nil)
