package face

import (
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Route 是诊断用的挂载记录。
type Route struct {
	Pattern string  `json:"pattern"`
	Framing Framing `json:"framing"`
}

// Mux 是某一个面的路由表；挂载时校验帧格式，并由帧格式决定写超时。
type Mux struct {
	face   Name
	mux    *http.ServeMux
	mu     sync.Mutex
	routes []Route
}

// NewMux 创建某个面的空路由表。
func NewMux(face Name) *Mux { return &Mux{face: face, mux: http.NewServeMux()} }

// Face 返回该路由表所属的面。
func (m *Mux) Face() Name { return m.face }

// Mount 挂载一条路由；不在该面允许列表内的帧格式返回错误，调用方应在启动时失败。
func (m *Mux) Mount(pattern string, framing Framing, handler http.Handler) error {
	if err := Check(m.face, framing); err != nil {
		return fmt.Errorf("mount %s: %w", pattern, err)
	}
	if framing == TerminalWS && pattern != "GET /api/workspaces/terminal/ws" {
		return fmt.Errorf("个人终端仅允许专用路由")
	}
	if handler == nil {
		return fmt.Errorf("mount %s: handler 为空", pattern)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.ContainsFunc(m.routes, func(route Route) bool { return route.Pattern == pattern }) {
		return fmt.Errorf("mount %s: 重复挂载", pattern)
	}
	m.mux.Handle(pattern, withFraming(m.face, framing, handler))
	m.routes = append(m.routes, Route{Pattern: pattern, Framing: framing})
	return nil
}

// MountFunc 是 Mount 的函数形式。
func (m *Mux) MountFunc(pattern string, framing Framing, handler http.HandlerFunc) error {
	return m.Mount(pattern, framing, handler)
}

// Routes 返回已挂载路由副本。
func (m *Mux) Routes() []Route {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.routes)
}

// ServeHTTP 实现 http.Handler。
func (m *Mux) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

// 客户端面上一问一答的帧格式有读写超时（沿用原 MCP 端口的 65 秒）；长连接（SSE、WS）
// 不设超时，由各自的心跳保活。服务器级别不设 ReadTimeout/WriteTimeout，否则长连接会被
// 截断。管理面与节点面保持原有行为，不在这里加超时。
const requestTimeout = 65 * time.Second

func withFraming(face Name, framing Framing, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		controller := http.NewResponseController(w)
		switch {
		case framing == SSE || framing == WS || framing == TerminalWS:
			_ = controller.SetWriteDeadline(time.Time{})
			_ = controller.SetReadDeadline(time.Time{})
		case face == Client:
			deadline := time.Now().Add(requestTimeout)
			_ = controller.SetWriteDeadline(deadline)
			_ = controller.SetReadDeadline(deadline)
		}
		handler.ServeHTTP(w, r)
	})
}

// NewServer 返回某个面的 http.Server：读请求头统一 5 秒，其余超时由路由的帧格式决定。
func NewServer(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10}
}

// RateLimit 按来源 IP 限制新请求速率，用于节点面握手完成前可达的路由（0054、0097）。
// 每个 IP 每秒补充 perSecond 个令牌，最多积攒 burst 个。
func RateLimit(perSecond float64, burst int, next http.Handler) http.Handler {
	limiter := &ipLimiter{rate: perSecond, burst: float64(burst), buckets: map[string]*bucket{}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if !limiter.allow(host, time.Now()) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "rate_limited", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type bucket struct {
	tokens float64
	at     time.Time
}

type ipLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	buckets map[string]*bucket
	sweep   time.Time
}

func (l *ipLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.sweep) > time.Minute {
		for k, b := range l.buckets {
			if now.Sub(b.at) > time.Minute {
				delete(l.buckets, k)
			}
		}
		l.sweep = now
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
	}
	b.tokens = min(l.burst, b.tokens+now.Sub(b.at).Seconds()*l.rate)
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
