// Package model 定义 model.endpoint@1 角色；此包不包含实现。
package model

import (
	"context"
	"time"
)

// Role 是 Manifest 中的角色名称。
const Role = "model.endpoint"

// Version 是角色主版本。
const Version = "1"

// Endpoints 为一次运行签发模型端点并报告实际服务记录。
type Endpoints interface {
	// Catalog 返回路由组目录；依赖不可达返回 unavailable。
	Catalog(ctx context.Context) ([]Route, error) // 路由组目录（来自各节点 Magpie）
	// Issue 签发运行端点；协议不支持返回 unavailable/proto_unsupported。
	Issue(ctx context.Context, run string, route string, proto string) (Endpoint, error)
	// Revoke 作废运行的临时令牌；依赖不可达返回 unavailable。
	Revoke(ctx context.Context, run string) error // 线程结束、令牌作废
	// Served 读取实际服务的模型记录；依赖不可达返回 unavailable。
	Served(ctx context.Context, run string, since time.Time) ([]ServedRecord, error) // 实际服务的 Provider 与模型
}

// Route 描述模型路由组支持的协议与服务节点。
type Route struct {
	ID     string   `json:"id"` // "magpie:coding-large"；"default" 是哨兵，不在目录中
	Label  string   `json:"label"`
	Protos []string `json:"protos"` // 该路由支持的接口："anthropic.messages" | "openai.chat" | "openai.responses"
	Nodes  []string `json:"nodes"`  // 可服务的节点（按优先级）
}

// Endpoint 是一次运行的临时端点与令牌，不得持久化或记录。
type Endpoint struct {
	BaseURL   string    `json:"base_url"` // Unimi 本次运行专用端点，不是 Magpie 的地址
	Proto     string    `json:"proto"`
	Token     string    `json:"token"` // 本次运行的临时令牌；不入库，不进日志
	ExpiresAt time.Time `json:"expires_at"`
}

// ServedRecord 是模型端点报告的真实服务记录，不含凭据。
type ServedRecord struct {
	Run      string    `json:"run"`
	Provider string    `json:"provider"`
	Model    string    `json:"model"`
	At       time.Time `json:"at"`
}
