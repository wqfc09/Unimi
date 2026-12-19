// Package mcpendpoint 定义 mcp.endpoint@1 角色；此包不包含实现。
package mcpendpoint

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

// Role 是 Manifest 中的角色名称。
const Role = "mcp.endpoint"

// Version 是角色主版本。
const Version = "1"

// Endpoints 是托管型 MCP 的目录、短期端点签发与撤销接口。
// Provider-specific 的 OpenAI/Gemini 配置仍由上层 adapter 负责。
type Endpoints interface {
	Catalog(context.Context) ([]Server, error)
	Issue(context.Context, string, string) (Access, error) // run, server
	Revoke(context.Context, string) error                  // run
}

// Server 是不含凭据的托管 MCP 目录项。
type Server struct {
	ID        string   `json:"id"`
	Label     string   `json:"label"`
	Transport string   `json:"transport"` // streamable_http
	Providers []string `json:"providers,omitempty"`
	Shared    bool     `json:"shared,omitempty"`
}

// Access 是一次运行的短期 MCP 访问能力。Token 只允许存在于运行时内，
// 不得写入数据库、清单、日志或普通事件。
type Access struct {
	Run       string    `json:"run"`
	Server    string    `json:"server"`
	URL       string    `json:"url"`
	Token     string    `json:"-"` // runtime-only; never serialize into events/config
	ExpiresAt time.Time `json:"expires_at"`
}

// MarshalJSON prevents accidental persistence of the short-lived token. The
// provider adapter receives Access in memory and extracts Token explicitly.
func (a Access) MarshalJSON() ([]byte, error) {
	type public struct {
		Run       string    `json:"run"`
		Server    string    `json:"server"`
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	return json.Marshal(public{Run: a.Run, Server: a.Server, URL: a.URL, ExpiresAt: a.ExpiresAt})
}

func (s Server) Validate() error {
	if strings.TrimSpace(s.ID) == "" || strings.ContainsAny(s.ID, "\r\n") {
		return errors.New("mcp server id is required")
	}
	if strings.TrimSpace(s.Label) == "" || strings.ContainsAny(s.Label, "\r\n") {
		return errors.New("mcp server label is required")
	}
	if s.Transport != "streamable_http" {
		return errors.New("mcp server transport must be streamable_http")
	}
	for _, provider := range s.Providers {
		if strings.TrimSpace(provider) == "" || strings.ContainsAny(provider, "\r\n") {
			return errors.New("mcp server provider is invalid")
		}
	}
	return nil
}

func (a Access) Validate(now time.Time) error {
	if strings.TrimSpace(a.Run) == "" || strings.ContainsAny(a.Run, "\r\n") {
		return errors.New("mcp access run is required")
	}
	if strings.TrimSpace(a.Server) == "" || strings.ContainsAny(a.Server, "\r\n") {
		return errors.New("mcp access server is required")
	}
	parsed, err := url.Parse(a.URL)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" || parsed.Path == "" {
		return errors.New("mcp access url must be a credential-free http(s) url")
	}
	if strings.TrimSpace(a.Token) == "" || strings.ContainsAny(a.Token, "\r\n") {
		return errors.New("mcp access token is required")
	}
	if now.IsZero() || !a.ExpiresAt.After(now) {
		return errors.New("mcp access must be unexpired")
	}
	return nil
}
