package oauth

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/roles/mcpendpoint"
)

type endpointLifecycleFixture struct {
	server  mcpendpoint.Server
	access  mcpendpoint.Access
	revoked map[string]bool
}

func (f *endpointLifecycleFixture) Catalog(context.Context) ([]mcpendpoint.Server, error) {
	return []mcpendpoint.Server{f.server}, nil
}

func (f *endpointLifecycleFixture) Issue(_ context.Context, run, server string) (mcpendpoint.Access, error) {
	if f.revoked[run] {
		return mcpendpoint.Access{}, context.Canceled
	}
	access := f.access
	access.Run, access.Server = run, server
	return access, nil
}

func (f *endpointLifecycleFixture) Revoke(_ context.Context, run string) error {
	f.revoked[run] = true
	return nil
}

func TestEndpointAdaptersShareIssueExpiryRevokeAndSecretBoundaries(t *testing.T) {
	now := time.Now().UTC()
	fixture := &endpointLifecycleFixture{
		server:  mcpendpoint.Server{ID: "tools", Label: "Tools", Transport: "streamable_http", Providers: []string{"openai", "gemini"}},
		access:  mcpendpoint.Access{URL: "https://mcp.example.test/mcp", Token: "runtime-fixture-token", ExpiresAt: now.Add(time.Minute)},
		revoked: make(map[string]bool),
	}
	access, err := fixture.Issue(context.Background(), "thr_joint", "tools")
	if err != nil {
		t.Fatal(err)
	}
	openai, err := OpenAISelfManagedFromEndpoint(fixture.server, access, now)
	if err != nil {
		t.Fatal(err)
	}
	gemini, err := GeminiFromEndpoint(fixture.server, access, now, "gemini-managed-credential")
	if err != nil {
		t.Fatal(err)
	}
	if openai.Headers["Authorization"] != "Bearer "+access.Token || gemini.Headers["Authorization"] != "Bearer "+access.Token {
		t.Fatalf("adapters did not share access token mapping: openai=%#v gemini=%#v", openai, gemini)
	}
	geminiConfig, err := gemini.ToolConfig()
	if err != nil {
		t.Fatal(err)
	}
	if geminiConfig["credential"] == access.Token || geminiConfig["credential"] != "gemini-managed-credential" {
		t.Fatalf("Gemini credential crossed Unimi token boundary: %#v", geminiConfig)
	}
	encoded, err := json.Marshal(access)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), access.Token) || strings.Contains(string(encoded), "token") {
		t.Fatalf("access token leaked into serialized access: %s", encoded)
	}
	if err := fixture.Revoke(context.Background(), access.Run); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Issue(context.Background(), access.Run, access.Server); err == nil {
		t.Fatal("revoked run received a new access")
	}
	if _, err := OpenAISelfManagedFromEndpoint(fixture.server, access, access.ExpiresAt); err == nil {
		t.Fatal("OpenAI adapter accepted expired access")
	}
	if _, err := GeminiFromEndpoint(fixture.server, access, access.ExpiresAt, "gemini-managed-credential"); err == nil {
		t.Fatal("Gemini adapter accepted expired access")
	}
}

func TestEndpointAdaptersKeepTokenOutOfURLAndBindCatalog(t *testing.T) {
	now := time.Now().UTC()
	server := mcpendpoint.Server{ID: "docs", Label: "Docs", Transport: "streamable_http", Providers: []string{"OpenAI", "gemini"}}
	access := mcpendpoint.Access{Run: "thr_1", Server: "docs", URL: "https://mcp.example.test/mcp", Token: "fixture-token", ExpiresAt: now.Add(time.Minute)}
	openai, err := OpenAISelfManagedFromEndpoint(server, access, now)
	if err != nil {
		t.Fatal(err)
	}
	if openai.URL != access.URL || openai.Headers["Authorization"] != "Bearer fixture-token" {
		t.Fatalf("unexpected OpenAI mapping: %+v", openai)
	}
	if openai.URL != "https://mcp.example.test/mcp" {
		t.Fatal("access token was placed in OpenAI URL")
	}
	gemini, err := GeminiFromEndpoint(server, access, now, "gemini-production")
	if err != nil {
		t.Fatal(err)
	}
	config, err := gemini.ToolConfig()
	if err != nil || config["credential"] != "gemini-production" {
		t.Fatalf("unexpected Gemini mapping: %#v err=%v", config, err)
	}
}

func TestEndpointAdaptersRejectExpiredOrMismatchedAccess(t *testing.T) {
	now := time.Now().UTC()
	server := mcpendpoint.Server{ID: "docs", Label: "Docs", Transport: "streamable_http", Providers: []string{"openai"}}
	cases := []mcpendpoint.Access{
		{Run: "thr_1", Server: "other", URL: "https://mcp.example.test/mcp", Token: "fixture", ExpiresAt: now.Add(time.Minute)},
		{Run: "thr_1", Server: "docs", URL: "https://mcp.example.test/mcp", Token: "fixture", ExpiresAt: now.Add(-time.Minute)},
	}
	for _, access := range cases {
		if _, err := OpenAISelfManagedFromEndpoint(server, access, now); err == nil {
			t.Fatalf("invalid endpoint access accepted: %+v", access)
		}
	}
	if _, err := GeminiFromEndpoint(server, mcpendpoint.Access{Run: "thr_1", Server: "docs", URL: "https://mcp.example.test/mcp", Token: "fixture", ExpiresAt: now.Add(time.Minute)}, now, ""); err == nil {
		t.Fatal("provider mismatch accepted")
	}
}

func TestProviderNeutralSpecMapsToOpenAIAndGeminiAtRequestBoundary(t *testing.T) {
	const ref = "secret://mcp/access"
	spec := MCPServerSpec{
		Name: "workspace_tools", URL: "https://mcp.example.test/mcp", Transport: "streamable_http",
		Credential: "gemini-managed", Auth: MCPAuth{SecretRef: ref, HeaderName: "Authorization", Scheme: "bearer"},
	}
	secrets := mcpSecrets{ref: []byte("short-lived")}
	openai, err := OpenAISelfManagedFromSpec(context.Background(), spec, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if openai.Headers["Authorization"] != "Bearer short-lived" || openai.URL != spec.URL {
		t.Fatalf("unexpected OpenAI mapping: %+v", openai)
	}
	gemini, err := GeminiFromSpec(context.Background(), spec, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if gemini.Headers["Authorization"] != "Bearer short-lived" || gemini.Credential != spec.Credential {
		t.Fatalf("unexpected Gemini mapping: %+v", gemini)
	}
	if _, err := GeminiFromSpec(context.Background(), spec, nil); err == nil {
		t.Fatal("nil SecretReader accepted")
	}
}
