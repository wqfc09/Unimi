package oauth

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
)

type mcpSecrets map[string][]byte

func (s mcpSecrets) Get(_ context.Context, ref string) ([]byte, error) {
	value, ok := s[ref]
	if !ok {
		return nil, &testSecretError{ref}
	}
	return append([]byte(nil), value...), nil
}

type testSecretError struct{ ref string }

func (e *testSecretError) Error() string { return "secret unavailable: " + e.ref }

func TestMCPServerSpecValidatesGeminiRemoteConstraints(t *testing.T) {
	base := MCPServerSpec{Name: "workspace_tools", URL: "https://mcp.example.test/mcp", Transport: "streamable_http"}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*MCPServerSpec)
		reason string
	}{
		{"sse", func(s *MCPServerSpec) { s.Transport = "sse" }, "mcp_transport_unsupported"},
		{"uppercase", func(s *MCPServerSpec) { s.Name = "Workspace" }, "mcp_name_invalid"},
		{"hyphen", func(s *MCPServerSpec) { s.Name = "workspace-tools" }, "mcp_name_invalid"},
		{"query", func(s *MCPServerSpec) { s.URL += "?token=fixture" }, "mcp_url_invalid"},
		{"credential", func(s *MCPServerSpec) { s.Credential = "github-production" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := base
			tc.mutate(&got)
			err := got.Validate()
			if tc.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || errs.Normalize(err).Reason != tc.reason {
				t.Fatalf("expected %s, got %v", tc.reason, err)
			}
		})
	}
}

func TestMCPResolveHeadersUsesScopedSecretReader(t *testing.T) {
	const ref = "secret://gemini/mcp_key"
	spec := MCPServerSpec{
		Name: "gemini_tools", URL: "https://mcp.example.test/mcp", Transport: "streamable_http",
		Auth: MCPAuth{SecretRef: ref, HeaderName: "Authorization", Scheme: "bearer"},
	}
	headers, err := spec.ResolveHeaders(context.Background(), mcpSecrets{ref: []byte("fixture-secret")})
	if err != nil {
		t.Fatal(err)
	}
	if got := headers.Get("Authorization"); got != "Bearer fixture-secret" {
		t.Fatalf("unexpected auth header %q", got)
	}
	if _, err := (MCPServerSpec{Name: "gemini_tools", URL: "https://mcp.example.test/mcp", Transport: "streamable_http", Auth: MCPAuth{SecretRef: ref, HeaderName: "Authorization", Scheme: "bearer"}}).ResolveHeaders(context.Background(), nil); err == nil {
		t.Fatal("nil SecretReader was accepted")
	}
}

func TestMCPAuthRequiresExactSecretReferenceAndNoInlineCredential(t *testing.T) {
	base := MCPServerSpec{Name: "gemini_tools", URL: "https://mcp.example.test/mcp", Transport: "streamable_http"}
	for _, auth := range []MCPAuth{
		{SecretRef: "fixture-secret", HeaderName: "Authorization", Scheme: "bearer"},
		{SecretRef: "secret://gemini/*", HeaderName: "Authorization", Scheme: "bearer"},
		{SecretRef: "secret://gemini/key", HeaderName: "Authorization", Scheme: "unknown"},
	} {
		base.Auth = auth
		if err := base.Validate(); err == nil {
			t.Fatalf("invalid auth accepted: %+v", auth)
		}
	}
}
