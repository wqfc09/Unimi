package magpie

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/model"
)

const maxBodyBytes = 16 << 20

// Catalog 仅采用上游标准目录中的真实 ID，并与显式验证过的协议配置求交。
func (m *Module) Catalog(ctx context.Context) ([]model.Route, error) {
	m.mu.Lock()
	running := m.server != nil && !m.closed
	m.mu.Unlock()
	if !running {
		return nil, errs.New(errs.Precondition, "endpoint_not_running", "本机模型代理尚未运行")
	}
	return m.catalog(ctx)
}
func (m *Module) catalog(ctx context.Context) ([]model.Route, error) {
	requestctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	req, err := http.NewRequestWithContext(requestctx, http.MethodGet, m.config.UpstreamURL+"/v1/models", nil)
	if err != nil {
		return nil, errs.Wrap(err, errs.Internal, "catalog_request_failed", "无法建立模型目录请求")
	}
	if err = m.authenticateUpstream(req); err != nil {
		return nil, err
	}
	response, err := m.client.Do(req)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "catalog_unavailable", "上游模型目录当前不可用")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errs.New(errs.Unavailable, "catalog_status_failed", "上游没有返回可用的模型目录")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "catalog_read_failed", "无法读取上游模型目录")
	}
	if len(data) > maxBodyBytes {
		return nil, errs.New(errs.Unavailable, "catalog_too_large", "上游模型目录超过大小限制")
	}
	var catalog struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err = json.Unmarshal(data, &catalog); err != nil || catalog.Object != "list" || catalog.Data == nil {
		return nil, errs.New(errs.Unavailable, "catalog_invalid", "上游未提供标准模型目录")
	}
	available := map[string]bool{}
	for _, entry := range catalog.Data {
		if entry.ID == "" {
			return nil, errs.New(errs.Unavailable, "catalog_invalid", "模型目录存在缺少 ID 的条目")
		}
		available[entry.ID] = true
	}
	routes := []model.Route{}
	for _, route := range m.config.Routes {
		if available[route.ID] {
			label := route.Label
			if label == "" {
				label = route.ID
			}
			routes = append(routes, model.Route{ID: route.ID, Label: label, Protos: append([]string(nil), route.Protos...), Nodes: []string{m.config.Node}})
		}
	}
	return routes, nil
}
func (m *Module) authenticateUpstream(req *http.Request) error {
	key, err := m.secrets.Get(req.Context(), m.config.SecretRef)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "upstream_secret_unavailable", "宿主无法读取已声明的上游凭据")
	}
	if len(key) == 0 || strings.ContainsAny(string(key), "\r\n") {
		return errs.New(errs.Precondition, "upstream_secret_invalid", "已声明的上游凭据为空或格式无效")
	}
	if m.config.UpstreamAuth == "bearer" {
		req.Header.Set("Authorization", "Bearer "+string(key))
	} else {
		req.Header.Set("X-Api-Key", string(key))
	}
	return nil
}

// ServeHTTP 只接受某一运行已签发协议的创建请求；目标 URL 与上游鉴权均由宿主构造。
func (m *Module) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := ""
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		token = strings.TrimPrefix(auth, "Bearer ")
	}
	if token == "" {
		token = r.Header.Get("X-Api-Key")
	}
	m.mu.Lock()
	m.prune()
	g := m.tokens[token]
	running := !m.closed
	m.mu.Unlock()
	if !running || g == nil || g.ctx.Err() != nil {
		fail(w, http.StatusUnauthorized, "endpoint_unauthorized", "模型端点令牌无效或已到期")
		return
	}
	if r.URL.IsAbs() || r.URL.RawQuery != "" || r.URL.Path != "/runs/"+g.path+"/v1"+protocolPaths[g.proto] {
		fail(w, http.StatusNotFound, "endpoint_path_invalid", "此运行未授权该请求路径")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "endpoint_method_invalid", "模型端点只接受 POST 创建请求")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "json_required", "模型端点需要 JSON 请求")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			fail(w, http.StatusRequestEntityTooLarge, "request_too_large", "模型请求超过大小限制")
		} else {
			fail(w, http.StatusBadRequest, "request_read_failed", "无法读取模型请求")
		}
		return
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(body, &fields); err != nil || fields == nil {
		fail(w, http.StatusBadRequest, "request_json_invalid", "模型请求必须为单个 JSON 对象")
		return
	}
	// 重建对象只保留一个 model 字段，客户端提供的其他路由值无法覆盖已签发授权。
	fields["model"], err = json.Marshal(g.route)
	if err != nil {
		fail(w, http.StatusInternalServerError, "route_encode_failed", "无法构造已授权路由")
		return
	}
	body, err = json.Marshal(fields)
	if err != nil {
		fail(w, http.StatusBadRequest, "request_json_invalid", "无法构造模型请求")
		return
	}
	requestctx, cancel := context.WithDeadline(r.Context(), g.endpoint.ExpiresAt)
	defer cancel()
	stop := context.AfterFunc(g.ctx, cancel)
	defer stop()
	upstream, err := http.NewRequestWithContext(requestctx, http.MethodPost, m.config.UpstreamURL+"/v1"+protocolPaths[g.proto], bytes.NewReader(body))
	if err != nil {
		fail(w, http.StatusInternalServerError, "upstream_request_failed", "无法构造上游请求")
		return
	}
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Accept", "application/json, text/event-stream")
	// 只转发协议版本；不会转发 Agent 提供的鉴权、供应商或路由控制头。
	if version := r.Header.Get("Anthropic-Version"); g.proto == "anthropic.messages" && version != "" {
		upstream.Header.Set("Anthropic-Version", version)
	}
	if err = m.authenticateUpstream(upstream); err != nil {
		fail(w, http.StatusServiceUnavailable, "upstream_secret_unavailable", "宿主无法注入已声明的上游凭据")
		return
	}
	response, err := m.client.Do(upstream)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if requestctx.Err() != nil {
			fail(w, http.StatusUnauthorized, "endpoint_ended", "本次运行的模型授权已结束")
		} else {
			fail(w, http.StatusBadGateway, "upstream_unavailable", "上游模型端点当前不可用")
		}
		return
	}
	defer response.Body.Close()
	// 非成功响应可能包含上游内部地址或鉴权细节，不向运行方转发其正文和头。
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		status := http.StatusBadGateway
		if response.StatusCode == http.StatusTooManyRequests {
			status = http.StatusTooManyRequests
		}
		fail(w, status, "upstream_rejected", "上游拒绝模型请求")
		return
	}
	responseType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || (responseType != "application/json" && responseType != "text/event-stream") {
		fail(w, http.StatusBadGateway, "upstream_content_invalid", "上游未返回已支持的模型响应格式")
		return
	}
	w.Header().Set("Content-Type", responseType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(response.StatusCode)
	if responseType == "text/event-stream" {
		if flushErr := http.NewResponseController(w).Flush(); flushErr != nil {
			return
		}
	}
	buffer := make([]byte, 32<<10)
	received := false
	for {
		n, readErr := response.Body.Read(buffer)
		if n > 0 {
			received = true
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				return
			}
			if responseType == "text/event-stream" {
				if flushErr := http.NewResponseController(w).Flush(); flushErr != nil {
					return
				}
			}
		}
		if readErr != nil {
			if readErr != io.EOF || !received {
				panic(http.ErrAbortHandler)
			}
			return
		}
	}
}
func fail(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	// 内容来自固定常量，既不带上游错误，也不带请求、令牌或凭据。
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}
