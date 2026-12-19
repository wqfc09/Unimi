package magpie

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/model"
)

const testKey = "host-only-isolated-test-key"
const testRef = "secret://magpie/test"

func TestProtocolsCatalogFixedRouteAndCredentials(t *testing.T) {
	for _, proto := range []string{"openai.chat", "openai.responses", "anthropic.messages"} {
		t.Run(proto, func(t *testing.T) {
			auth := "bearer"
			if proto == "anthropic.messages" {
				auth = "x-api-key"
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if auth == "bearer" && r.Header.Get("Authorization") != "Bearer "+testKey {
					t.Error("宿主凭据未在上游鉴权头注入")
				}
				if auth == "x-api-key" && r.Header.Get("X-Api-Key") != testKey {
					t.Error("宿主凭据未在上游 API Key 头注入")
				}
				if r.URL.Path == "/v1/models" {
					catalogResponse(w)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/v1"+protocolPaths[proto] {
					t.Error("转发了未授权的方法或路径")
				}
				if r.Header.Get("X-Magpie-Route") != "" || r.Header.Get("Openai-Project") != "" {
					t.Error("透传了 Agent 路由控制头")
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				if string(body["model"]) != `"group/cheap"` || string(body["reasoning_effort"]) != `"high"` || string(body["marker"]) != "9007199254740993" {
					t.Error("路由未固定或请求字段被改写")
				}
				if proto == "anthropic.messages" && r.Header.Get("Anthropic-Version") != "2023-06-01" {
					t.Error("丢失协议版本头")
				}
				w.Header().Set("Authorization", testKey)
				w.Header().Set("X-Api-Key", testKey)
				w.Header().Set("Set-Cookie", testKey)
				w.Header().Set("Location", testKey)
				w.Header().Set("Content-Type", "application/json")
				if string(body["force_error"]) == "true" {
					w.WriteHeader(http.StatusInternalServerError)
					io.WriteString(w, testKey)
					return
				}
				io.WriteString(w, `{"model":"actual-model","ok":true}`)
			}))
			defer upstream.Close()
			m, h := newTestModule(t, upstream.URL, auth, time.Minute, 4)
			routes, err := m.Catalog(context.Background())
			if err != nil || len(routes) != 1 || routes[0].ID != "group/cheap" || len(routes[0].Protos) != 3 {
				t.Fatalf("目录与显式支持协议求交失败: %v", err)
			}
			endpoint, err := h.provided.Issue(context.Background(), "run-a", "group/cheap", proto)
			if err != nil {
				t.Fatal(err)
			}
			if endpoint.BaseURL == upstream.URL || strings.HasPrefix(endpoint.BaseURL, upstream.URL+"/") || endpoint.Token == testKey || len(endpoint.Token) < 40 {
				t.Fatal("端点未隔离上游地址或凭据")
			}
			encoded, err := json.Marshal([]any{endpoint, m.config})
			if err != nil || strings.Contains(string(encoded), testKey) {
				t.Fatal("端点或配置泄漏宿主凭据")
			}
			body := `{"model":"group/expensive","model":"another-expensive","reasoning_effort":"high","marker":9007199254740993,"messages":[]}`
			response := request(t, endpoint, http.MethodPost, protocolPaths[proto], body)
			payload := readResponse(t, response)
			if response.StatusCode != http.StatusOK || !strings.Contains(payload, `"ok":true`) {
				t.Fatalf("模型响应未成功转发: status=%d", response.StatusCode)
			}
			if strings.Contains(payload, testKey) || strings.Contains(encodeHeaders(response.Header), testKey) {
				t.Fatal("上游凭据头泄漏到运行端点")
			}
			for _, bad := range []struct{ method, path string }{{http.MethodGet, protocolPaths[proto]}, {http.MethodPost, "/models"}, {http.MethodPost, protocolPaths[proto] + "?url=http://127.0.0.1:1"}, {http.MethodPost, "/admin"}} {
				blocked := request(t, endpoint, bad.method, bad.path, body)
				readResponse(t, blocked)
				if blocked.StatusCode < 400 {
					t.Error("未授权的方法或路径被接受")
				}
			}
			failed := request(t, endpoint, http.MethodPost, protocolPaths[proto], strings.TrimSuffix(body, "}")+`,"force_error":true}`)
			message := readResponse(t, failed)
			if failed.StatusCode != http.StatusBadGateway || strings.Contains(message, testKey) || strings.Contains(encodeHeaders(failed.Header), testKey) {
				t.Fatal("上游错误被当作成功或泄漏凭据")
			}
			if records, err := m.Served(context.Background(), "run-a", time.Time{}); records != nil || errorReason(err) != "served_evidence_unavailable" {
				t.Fatal("把请求路由或目录所属组织冒充实际服务证据")
			}
		})
	}
	for _, change := range []func(*Config){func(c *Config) { c.UpstreamURL = "http://192.0.2.1:1234" }, func(c *Config) { c.UpstreamURL = "http://localhost:1234" }, func(c *Config) { c.UpstreamURL = "http://127.0.0.1:1234/admin" }, func(c *Config) { c.ListenAddress = "0.0.0.0:0" }, func(c *Config) { c.SecretRef = "secret://magpie/*" }} {
		cfg := testConfig("http://127.0.0.1:1234", "bearer", time.Minute, 4)
		change(&cfg)
		if _, err := New(cfg); err == nil {
			t.Error("接受了范围之外的上游、监听或秘密引用")
		}
	}
}

func TestIssueBoundedIdempotencyRevocationAndExpiry(t *testing.T) {
	var hold atomic.Bool
	entered := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			if hold.Load() {
				entered <- struct{}{}
				<-r.Context().Done()
				return
			}
			catalogResponse(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	m, _ := newTestModule(t, upstream.URL, "bearer", time.Minute, 1)
	ctx := context.Background()
	first, err := m.Issue(ctx, "run-a", "group/cheap", "openai.responses")
	if err != nil {
		t.Fatal(err)
	}
	same, err := m.Issue(ctx, "run-a", "group/cheap", "openai.responses")
	if err != nil || same != first {
		t.Fatal("同运行重复签发没有复用既有授权")
	}
	if _, err = m.Issue(ctx, "run-a", "group/cheap", "openai.chat"); errorReason(err) != "run_endpoint_conflict" {
		t.Fatal("同运行冲突协议未拒绝")
	}
	if _, err = m.Issue(ctx, "run-b", "group/cheap", "openai.responses"); errorReason(err) != "endpoint_capacity" {
		t.Fatal("活动运行数量没有上界")
	}
	if err = m.Revoke(ctx, "run-a"); err != nil {
		t.Fatal(err)
	}
	if err = m.Revoke(ctx, "run-a"); err != nil {
		t.Fatal(err)
	}
	rejected := request(t, first, http.MethodPost, "/responses", `{}`)
	readResponse(t, rejected)
	if rejected.StatusCode != http.StatusUnauthorized {
		t.Fatal("撤销后旧令牌仍可使用")
	}
	hold.Store(true)
	issued := make(chan error, 1)
	go func() { _, err := m.Issue(ctx, "pending-run", "group/cheap", "openai.responses"); issued <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("签发没有请求标准目录")
	}
	if err = m.Revoke(ctx, "pending-run"); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-issued:
		if errorReason(err) != "endpoint_issue_cancelled" {
			t.Fatal("撤销中的签发产生了有效授权")
		}
	case <-time.After(time.Second):
		t.Fatal("撤销没有取消进行中的目录请求")
	}
	m.mu.Lock()
	remaining := len(m.runs) + len(m.tokens) + len(m.issuing)
	m.mu.Unlock()
	if remaining != 0 {
		t.Fatal("已撤销的签发仍保留授权")
	}
	hold.Store(false)
	expiring, _ := newTestModule(t, upstream.URL, "bearer", 40*time.Millisecond, 1)
	endpoint, err := expiring.Issue(ctx, "short-run", "group/cheap", "openai.responses")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(endpoint.ExpiresAt) + 10*time.Millisecond)
	expired := request(t, endpoint, http.MethodPost, "/responses", `{}`)
	readResponse(t, expired)
	if expired.StatusCode != http.StatusUnauthorized {
		t.Fatal("到期后旧令牌仍可用")
	}
	renewed, err := expiring.Issue(ctx, "short-run", "group/cheap", "openai.responses")
	if err != nil || renewed.Token == endpoint.Token {
		t.Fatal("过期运行没有得到全新令牌")
	}
}

func TestStreamForwardingAndCancellation(t *testing.T) {
	for _, mode := range []string{"client", "revoke", "expiry", "before_headers"} {
		t.Run(mode, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			cancelled := make(chan struct{}, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					catalogResponse(w)
					return
				}
				io.Copy(io.Discard, r.Body)
				r.Body.Close()
				if mode != "before_headers" {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {\"text\":\"first\"}\n\n")
					http.NewResponseController(w).Flush()
				}
				entered <- struct{}{}
				<-r.Context().Done()
				cancelled <- struct{}{}
			}))
			defer upstream.Close()
			ttl := time.Minute
			if mode == "expiry" {
				ttl = 80 * time.Millisecond
			}
			m, _ := newTestModule(t, upstream.URL, "bearer", ttl, 1)
			endpoint, err := m.Issue(context.Background(), "stream-run", "group/cheap", "openai.responses")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.BaseURL+"/responses", strings.NewReader(`{"stream":true}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+endpoint.Token)
			type result struct {
				response *http.Response
				err      error
			}
			resultCh := make(chan result, 1)
			go func() { response, err := http.DefaultClient.Do(req); resultCh <- result{response, err} }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("上游流没有开始")
			}
			if mode == "before_headers" {
				if err = m.Revoke(context.Background(), "stream-run"); err != nil {
					t.Fatal(err)
				}
			}
			var response *http.Response
			select {
			case got := <-resultCh:
				if got.err != nil {
					t.Fatal("流响应连接失败")
				}
				response = got.response
			case <-time.After(time.Second):
				t.Fatal("代理缓冲了流式响应")
			}
			defer response.Body.Close()
			if mode == "before_headers" {
				if response.StatusCode != http.StatusUnauthorized {
					t.Fatal("头到达前撤销被当作空成功")
				}
				readResponse(t, response)
			} else {
				line, err := bufio.NewReader(response.Body).ReadString('\n')
				if err != nil || line != "data: {\"text\":\"first\"}\n" {
					t.Fatal("首段流数据未原样及时转发")
				}
				if mode == "client" {
					cancel()
				}
				if mode == "revoke" {
					if err = m.Revoke(context.Background(), "stream-run"); err != nil {
						t.Fatal(err)
					}
				}
			}
			select {
			case <-cancelled:
			case <-time.After(time.Second):
				t.Fatal("取消、撤销或到期没有关闭上游流")
			}
		})
	}
}

func testConfig(upstream, auth string, ttl time.Duration, limit int) Config {
	return Config{UpstreamURL: upstream, SecretRef: testRef, UpstreamAuth: auth, Node: "node_test", TokenTTL: ttl, MaxRuns: limit, Routes: []RouteConfig{{ID: "group/cheap", Label: "已配置便宜路由", Protos: []string{"openai.chat", "openai.responses", "anthropic.messages"}}}}
}
func newTestModule(t *testing.T, upstream, auth string, ttl time.Duration, limit int) (*Module, *endpointHost) {
	t.Helper()
	m, err := New(testConfig(upstream, auth, ttl, limit))
	if err != nil {
		t.Fatal(err)
	}
	h := &endpointHost{}
	if err = m.Provision(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := m.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return m, h
}
func catalogResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"object":"list","data":[{"id":"group/cheap","owned_by":"catalog-owner"},{"id":"group/expensive","owned_by":"catalog-owner"}]}`)
}
func request(t *testing.T, endpoint model.Endpoint, method, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, endpoint.BaseURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Magpie-Route", "group/expensive")
	req.Header.Set("Openai-Project", "untrusted-project")
	if endpoint.Proto == "anthropic.messages" {
		req.Header.Set("X-Api-Key", endpoint.Token)
		req.Header.Set("Anthropic-Version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+endpoint.Token)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}
func readResponse(t *testing.T, response *http.Response) string {
	t.Helper()
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
func encodeHeaders(h http.Header) string { b, _ := json.Marshal(h); return string(b) }
func errorReason(err error) string {
	var e *errs.Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

type endpointHost struct {
	host.Host
	provided model.Endpoints
}

func (h *endpointHost) ProvideRole(role string, impl any) error {
	if role != model.Role {
		return errors.New("错误角色")
	}
	endpoint, ok := impl.(model.Endpoints)
	if !ok {
		return errors.New("错误契约")
	}
	h.provided = endpoint
	return nil
}
func (h *endpointHost) Secrets() host.SecretReader { return isolatedSecrets{} }

type isolatedSecrets struct{}

func (isolatedSecrets) Get(_ context.Context, ref string) ([]byte, error) {
	if ref != testRef {
		return nil, errors.New("越过声明引用")
	}
	return []byte(testKey), nil
}
