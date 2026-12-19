package oauth

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
)

// MCPServerSpec 是远程 MCP 的 provider-neutral 描述。Transport 固定为
// streamable_http；具体提供者（例如 Gemini Interactions）只需把该描述
// 序列化成自己的 mcp_server 工具，而不应自己读取 Secret backend。
type MCPServerSpec struct {
	Name       string
	URL        string
	Transport  string
	Credential string // 提供者托管的凭据名称，不是秘密值
	Auth       MCPAuth
}

// MCPAuth 描述一次性请求头的秘密引用。SecretRef 必须是精确引用；读取
// 仍由宿主注入的 SecretReader 完成，因此插件不能越过既有 Secret/Authz。
type MCPAuth struct {
	SecretRef  string
	HeaderName string
	Scheme     string // bearer | api_key | raw
}

var (
	mcpNamePattern       = regexp.MustCompile(`^[a-z0-9_]+$`)
	mcpCredentialPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	mcpSecretRefPattern  = regexp.MustCompile(`^secret://[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)
	mcpHeaderPattern     = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)
)

// Validate checks the provider-neutral authentication declaration without
// reading a secret. Secret values remain owned by the host SecretReader.
func (a MCPAuth) Validate() error {
	if a.SecretRef == "" {
		if a.HeaderName != "" || a.Scheme != "" {
			return errs.New(errs.InvalidInput, "mcp_auth_invalid", "MCP 鉴权头必须绑定精确 secret:// 引用")
		}
		return nil
	}
	if !mcpSecretRefPattern.MatchString(a.SecretRef) {
		return errs.New(errs.InvalidInput, "mcp_secret_ref_invalid", "MCP 鉴权只接受精确 secret:// 引用")
	}
	if !mcpHeaderPattern.MatchString(a.HeaderName) || http.CanonicalHeaderKey(a.HeaderName) == "" {
		return errs.New(errs.InvalidInput, "mcp_header_invalid", "MCP 鉴权头名称无效")
	}
	switch a.Scheme {
	case "bearer", "api_key", "raw":
	default:
		return errs.New(errs.InvalidInput, "mcp_auth_scheme_invalid", "MCP 鉴权方案必须为 bearer、api_key 或 raw")
	}
	return nil
}

// Resolve reads one exact secret at the request boundary and returns a
// temporary header value. The returned string must not be persisted or logged.
func (a MCPAuth) Resolve(ctx context.Context, secrets host.SecretReader) (string, error) {
	if err := a.Validate(); err != nil {
		return "", err
	}
	if a.SecretRef == "" {
		return "", nil
	}
	if secrets == nil {
		return "", errs.New(errs.Precondition, "mcp_secret_reader_required", "MCP 鉴权需要宿主 SecretReader")
	}
	value, err := secrets.Get(ctx, a.SecretRef)
	if err != nil {
		return "", err
	}
	if len(value) == 0 || strings.ContainsAny(string(value), "\r\n") {
		return "", errs.New(errs.Precondition, "mcp_secret_invalid", "MCP 鉴权秘密为空或包含非法换行")
	}
	defer func() {
		for i := range value {
			value[i] = 0
		}
	}()
	switch a.Scheme {
	case "bearer":
		return "Bearer " + string(value), nil
	case "api_key", "raw":
		return string(value), nil
	default:
		return "", errs.New(errs.InvalidInput, "mcp_auth_scheme_invalid", "MCP 鉴权方案无效")
	}
}

// Validate 检查 Gemini remote MCP 当前要求的保守子集：仅 Streamable HTTP，
// 名称采用小写字母、数字和下划线，URL 不携带用户信息或查询凭据。
func (s MCPServerSpec) Validate() error {
	if !mcpNamePattern.MatchString(s.Name) {
		return errs.New(errs.InvalidInput, "mcp_name_invalid", "MCP 名称必须仅包含小写字母、数字和下划线")
	}
	if s.Transport != "streamable_http" {
		return errs.New(errs.InvalidInput, "mcp_transport_unsupported", "远程 MCP 只支持 Streamable HTTP")
	}
	parsed, err := url.Parse(s.URL)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return errs.New(errs.InvalidInput, "mcp_url_invalid", "MCP URL 必须是无凭据、查询串和片段的 HTTP(S) 地址")
	}
	if s.Credential != "" && !mcpCredentialPattern.MatchString(s.Credential) {
		return errs.New(errs.InvalidInput, "mcp_credential_invalid", "MCP credential 必须是非空单行标识")
	}
	return s.Auth.Validate()
}

// ResolveHeaders 在请求边界读取一次秘密并生成临时 HTTP 头。调用方必须
// 在请求完成后丢弃返回值；此函数不会持久化、记录或返回 SecretRef 以外的
// provider 凭据。宿主 SecretReader 已在边界完成声明范围与授权检查。
func (s MCPServerSpec) ResolveHeaders(ctx context.Context, secrets host.SecretReader) (http.Header, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	headers := make(http.Header)
	if s.Auth.SecretRef == "" {
		return headers, nil
	}
	if secrets == nil {
		return nil, errs.New(errs.Precondition, "mcp_secret_reader_required", "MCP 鉴权需要宿主 SecretReader")
	}
	headerValue, err := s.Auth.Resolve(ctx, secrets)
	if err != nil {
		return nil, err
	}
	headers.Set(s.Auth.HeaderName, headerValue)
	return headers, nil
}
