package oauth

import (
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// GeminiMCPServer is the runtime-only mcp_server shape accepted by Gemini.
// Credential is an opaque Gemini-managed name; Headers may contain only
// short-lived request credentials and must not be persisted by the caller.
type GeminiMCPServer struct {
	Name       string
	URL        string
	Headers    map[string]string
	Credential string
}

func (s GeminiMCPServer) Validate() error {
	spec := MCPServerSpec{Name: s.Name, URL: s.URL, Transport: "streamable_http", Credential: s.Credential}
	if err := spec.Validate(); err != nil {
		return err
	}
	for name, value := range s.Headers {
		if !validHeaderName(name) || strings.ContainsAny(value, "\r\n") {
			return errs.New(errs.InvalidInput, "gemini_mcp_header_invalid", "Gemini MCP header 无效")
		}
	}
	return nil
}

// ToolConfig returns the runtime-only Gemini mcp_server tool shape.
func (s GeminiMCPServer) ToolConfig() (map[string]any, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	result := map[string]any{"type": "mcp_server", "name": s.Name, "url": s.URL}
	if len(s.Headers) > 0 {
		headers := make(map[string]string, len(s.Headers))
		for name, value := range s.Headers {
			headers[name] = value
		}
		result["headers"] = headers
	}
	if s.Credential != "" {
		result["credential"] = s.Credential
	}
	return result, nil
}
