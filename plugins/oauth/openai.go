package oauth

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	runtimecontract "github.com/wqfc09/unimi/core/contract/roles/runtime"
)

// OpenAIHostedMCP describes a Responses API hosted MCP tool. The hosted path
// is deliberately separate from the self-managed client path: OpenAI owns the
// remote tool connection and Unimi must not proxy its tool traffic.
type OpenAIHostedMCP struct {
	ServerLabel     string
	ServerURL       string
	ConnectorID     string
	Authorization   string // short-lived connector authorization; never persisted
	RequireApproval string // always | never
}

// OpenAISelfManagedMCP describes a runtime-owned Streamable HTTP connection.
// Headers are ephemeral runtime values and may include a short-lived bearer.
type OpenAISelfManagedMCP struct {
	Name    string
	URL     string
	Headers map[string]string
}

func (s OpenAIHostedMCP) Validate() error {
	if strings.TrimSpace(s.ServerLabel) == "" || strings.ContainsAny(s.ServerLabel, "\r\n") {
		return errs.New(errs.InvalidInput, "openai_mcp_label_invalid", "OpenAI Hosted MCP 的 server_label 不能为空或包含换行")
	}
	if (s.ServerURL == "") == (s.ConnectorID == "") {
		return errs.New(errs.InvalidInput, "openai_mcp_target_invalid", "Hosted MCP 必须且只能指定 server_url 或 connector_id")
	}
	if s.ServerURL != "" {
		if err := validateMCPHTTPURL(s.ServerURL); err != nil {
			return err
		}
		if s.Authorization != "" {
			return errs.New(errs.InvalidInput, "openai_mcp_authorization_invalid", "server_url 模式不接受 connector authorization")
		}
	} else {
		if !validOpaqueIdentifier(s.ConnectorID) {
			return errs.New(errs.InvalidInput, "openai_mcp_connector_invalid", "connector_id 必须是非空单行标识")
		}
		if s.Authorization == "" || strings.ContainsAny(s.Authorization, "\r\n") {
			return errs.New(errs.InvalidInput, "openai_mcp_authorization_invalid", "connector 模式需要临时 authorization")
		}
	}
	if s.RequireApproval != "" && s.RequireApproval != "always" && s.RequireApproval != "never" {
		return errs.New(errs.InvalidInput, "openai_mcp_approval_invalid", "require_approval 必须为 always 或 never")
	}
	return nil
}

// ToolConfig returns the JSON-shaped Hosted MCP config for Responses API.
// The caller must treat connector authorization as short-lived sensitive data.
func (s OpenAIHostedMCP) ToolConfig() (map[string]any, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	result := map[string]any{"type": "mcp", "server_label": s.ServerLabel}
	if s.ServerURL != "" {
		result["server_url"] = s.ServerURL
	} else {
		result["connector_id"] = s.ConnectorID
		result["authorization"] = s.Authorization
	}
	if s.RequireApproval != "" {
		result["require_approval"] = s.RequireApproval
	}
	return result, nil
}

func (s OpenAISelfManagedMCP) Validate() error {
	if strings.TrimSpace(s.Name) == "" || strings.ContainsAny(s.Name, "\r\n") {
		return errs.New(errs.InvalidInput, "openai_mcp_name_invalid", "自管 MCP 名称不能为空或包含换行")
	}
	if err := validateMCPHTTPURL(s.URL); err != nil {
		return err
	}
	for name, value := range s.Headers {
		if !validHeaderName(name) || strings.ContainsAny(value, "\r\n") {
			return errs.New(errs.InvalidInput, "openai_mcp_header_invalid", "自管 MCP header 无效")
		}
	}
	return nil
}

// RuntimeServer converts the self-managed config to the existing runtime
// contract. It copies headers so later caller mutation cannot alter the spec.
func (s OpenAISelfManagedMCP) RuntimeServer() (runtimecontract.MCPServer, error) {
	if err := s.Validate(); err != nil {
		return runtimecontract.MCPServer{}, err
	}
	headers := make(map[string]string, len(s.Headers))
	for name, value := range s.Headers {
		headers[http.CanonicalHeaderKey(name)] = value
	}
	return runtimecontract.MCPServer{Name: s.Name, URL: s.URL, Headers: headers}, nil
}

func validateMCPHTTPURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return errs.New(errs.InvalidInput, "openai_mcp_url_invalid", "MCP URL 必须是无凭据、查询串和片段的 HTTP(S) 地址")
	}
	return nil
}

func validOpaqueIdentifier(value string) bool {
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return false
	}
	for _, r := range value {
		if r == '-' || r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' {
			continue
		}
		return false
	}
	return true
}

func validHeaderName(value string) bool {
	if value == "" || http.CanonicalHeaderKey(value) == "" || strings.ContainsAny(value, "\r\n:") {
		return false
	}
	for _, r := range value {
		if r <= 32 || r >= 127 {
			return false
		}
	}
	return true
}
