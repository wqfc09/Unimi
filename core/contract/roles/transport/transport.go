// Package transport 定义 transport@1 角色；实现负责把字节送到对端，
// Core 仍在取得的连接上执行节点签名握手与逐次授权。
package transport

import (
	"context"
	"net"
	"time"
)

// Role 是 Manifest 中的角色名称。
const Role = "transport"

// Version 是角色主版本。
const Version = "1"

// Transport 描述一种可插拔的节点间传输。实现不决定路由，也不替代
// Core 的节点身份认证；Core 在 Dial/Listen 返回的连接上执行握手。
type Transport interface {
	// Scheme 返回稳定的传输方案名，如 direct、tailscale、cloudflare。
	Scheme() string
	// Endpoints 返回本节点可被对端访问的地址。
	Endpoints(context.Context) ([]Endpoint, error)
	// Dial 连接到一个由本传输提供的端点。
	Dial(context.Context, Endpoint) (net.Conn, error)
	// Listen 开始监听本传输的入站连接；监听地址与生命周期由调用方管理。
	Listen(context.Context) (net.Listener, error)
	// Probe 测量本传输到指定端点的可达性与质量，不建立业务会话。
	Probe(context.Context, Endpoint) (Quality, error)
	// Properties 描述该传输的安全与大小边界，供 Core 选路与校验。
	Properties() Properties
}

// Endpoint 是一个不透明的传输地址；Address 的格式由 Scheme 解释。
type Endpoint struct {
	Scheme  string `json:"scheme"`
	Address string `json:"address"`
	Node    string `json:"node,omitempty"`
}

// Quality 是一次 Probe 的结果；Reachable 为 false 时 Reason 应说明原因。
type Quality struct {
	Reachable bool          `json:"reachable"`
	RTT       time.Duration `json:"rtt,omitempty"`
	Reason    string        `json:"reason,omitempty"`
}

// Properties 是 Core 选路所需的最小传输属性。
type Properties struct {
	Encrypted    bool  `json:"encrypted"`
	Relayed      bool  `json:"relayed"`
	MaxBodyBytes int64 `json:"max_body_bytes,omitempty"`
}
