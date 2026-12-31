// Package face 登记本节点的全部网络入口（0097）。
//
// 每个“面”有自己的线路、认证方式与允许的帧格式；路由挂载时必须指明帧格式，
// 不在该面允许列表内的组合在启动时报错。net.Listen 只出现在本包。
package face

import (
	"fmt"
	"slices"
)

// Name 是入口面的名字，按“对面是谁”划分。
type Name string

const (
	// Admin 是本机命令行使用的管理面：固定 Unix socket，文件权限加对端 uid。
	Admin Name = "admin"
	// SSH 是显式启动的独立个人登录与 SFTP 服务。
	SSH Name = "ssh"
	// Peer 是其他节点使用的节点面：节点密钥签名握手。
	Peer Name = "peer"
	// Client 是浏览器、外部 MCP 客户端与本机 Agent 使用的客户端面：只听回环，
	// 对外由 nginx 或 Cloudflare 终结 HTTPS。
	Client Name = "client"
	// SandboxControl 是本节点沙箱内运行时使用的控制通道：每次运行一个私有目录。
	SandboxControl Name = "sandbox_control"
	// Model 是模型端点（Magpie 透传）；不属于四个面，但同样登记。
	Model Name = "model"
)

// Framing 是字节切成消息的方式；语义层不知道它。
type Framing string

const (
	// SSHTransport 表示独立 SSH 协议连接。
	SSHTransport Framing = "ssh"
	// HTTPJSON 是一问一答的 JSON 请求与响应。
	HTTPJSON Framing = "httpjson"
	// UnixFD 是使用 Unix 辅助数据传递文件描述符的本机协议。
	UnixFD Framing = "unix-fd"
	// SSE 是服务端推送的 text/event-stream。
	SSE Framing = "sse"
	// WS 是 WebSocket 消息。
	WS Framing = "ws"
	// TerminalWS 只允许个人终端专用路由。
	TerminalWS Framing = "terminal-ws"
	// NDJSON 是按行分隔的 JSON（含现有分帧）。
	NDJSON Framing = "ndjson"
	// MCPStreamable 是 MCP Streamable HTTP，由 MCP SDK 自己处理分帧。
	MCPStreamable Framing = "mcp-streamable"
	// Static 是前端外壳与插件页面的静态资源。
	Static Framing = "static"
)

// allowed 是各面允许的帧格式（0097 决定 1、3）。
//
// 节点面上的 httpjson 只用于握手前的配对与取秘；sse 仅作建连前降级。
// 模型端点是透传，进来什么协议出去就是什么协议。
var allowed = map[Name][]Framing{
	Admin:          {HTTPJSON, UnixFD},
	SSH:            {SSHTransport},
	Peer:           {WS, HTTPJSON, SSE},
	Client:         {HTTPJSON, SSE, MCPStreamable, Static, TerminalWS},
	SandboxControl: {NDJSON, HTTPJSON},
	Model:          {HTTPJSON, SSE, WS},
}

// Allowed 返回某个面允许的帧格式副本。
func Allowed(face Name) []Framing { return slices.Clone(allowed[face]) }

// Check 校验面与帧格式的组合。
func Check(face Name, framing Framing) error {
	list, ok := allowed[face]
	if !ok {
		return fmt.Errorf("face %q 未登记", face)
	}
	if !slices.Contains(list, framing) {
		return fmt.Errorf("face %q 不允许帧格式 %q", face, framing)
	}
	return nil
}
