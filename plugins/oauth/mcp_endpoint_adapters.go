package oauth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/mcpendpoint"
)

// OpenAISelfManagedFromEndpoint maps a provider-neutral hosted endpoint into
// the runtime-owned OpenAI Streamable HTTP shape. The access token remains in
// the returned ephemeral header and is never placed in the URL.
func OpenAISelfManagedFromEndpoint(server mcpendpoint.Server, access mcpendpoint.Access, now time.Time) (OpenAISelfManagedMCP, error) {
	if err := validateEndpointBinding(server, access, "openai", now); err != nil {
		return OpenAISelfManagedMCP{}, err
	}
	return OpenAISelfManagedMCP{Name: server.Label, URL: access.URL, Headers: map[string]string{"Authorization": "Bearer " + access.Token}}, nil
}

// GeminiFromEndpoint maps a provider-neutral hosted endpoint into Gemini's
// runtime-only mcp_server shape. Credential remains provider-managed and is
// intentionally not inferred from the Unimi access token.
func GeminiFromEndpoint(server mcpendpoint.Server, access mcpendpoint.Access, now time.Time, credential string) (GeminiMCPServer, error) {
	if err := validateEndpointBinding(server, access, "gemini", now); err != nil {
		return GeminiMCPServer{}, err
	}
	return GeminiMCPServer{Name: server.ID, URL: access.URL, Headers: map[string]string{"Authorization": "Bearer " + access.Token}, Credential: credential}, nil
}

func validateEndpointBinding(server mcpendpoint.Server, access mcpendpoint.Access, provider string, now time.Time) error {
	if err := server.Validate(); err != nil {
		return fmt.Errorf("mcp server invalid: %w", err)
	}
	if err := access.Validate(now); err != nil {
		return fmt.Errorf("mcp access invalid: %w", err)
	}
	if access.Server != server.ID {
		return fmt.Errorf("mcp access server does not match catalog server")
	}
	if len(server.Providers) == 0 {
		return nil
	}
	for _, candidate := range server.Providers {
		if strings.EqualFold(candidate, provider) {
			return nil
		}
	}
	return fmt.Errorf("mcp server does not support provider %s", provider)
}

// OpenAISelfManagedFromSpec resolves a provider-neutral MCP declaration into
// the runtime-owned Streamable HTTP shape. Secret material is read only at the
// request boundary and is never included in the returned URL.
func OpenAISelfManagedFromSpec(ctx context.Context, spec MCPServerSpec, secrets host.SecretReader) (OpenAISelfManagedMCP, error) {
	if err := spec.Validate(); err != nil {
		return OpenAISelfManagedMCP{}, err
	}
	headers, err := spec.ResolveHeaders(ctx, secrets)
	if err != nil {
		return OpenAISelfManagedMCP{}, err
	}
	return OpenAISelfManagedMCP{Name: spec.Name, URL: spec.URL, Headers: headersToMap(headers)}, nil
}

// GeminiFromSpec maps the same provider-neutral declaration to Gemini's
// mcp_server shape. Credential remains an opaque Gemini-managed name.
func GeminiFromSpec(ctx context.Context, spec MCPServerSpec, secrets host.SecretReader) (GeminiMCPServer, error) {
	if err := spec.Validate(); err != nil {
		return GeminiMCPServer{}, err
	}
	headers, err := spec.ResolveHeaders(ctx, secrets)
	if err != nil {
		return GeminiMCPServer{}, err
	}
	return GeminiMCPServer{Name: spec.Name, URL: spec.URL, Headers: headersToMap(headers), Credential: spec.Credential}, nil
}

func headersToMap(headers http.Header) map[string]string {
	result := make(map[string]string, len(headers))
	for name, values := range headers {
		if len(values) > 0 {
			result[http.CanonicalHeaderKey(name)] = values[0]
		}
	}
	return result
}
