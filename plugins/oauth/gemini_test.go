package oauth

import "testing"

func TestGeminiMCPToolConfigSeparatesCredentialAndHeaders(t *testing.T) {
	spec := GeminiMCPServer{
		Name: "workspace_tools", URL: "https://mcp.example.test/mcp",
		Credential: "gemini-production",
		Headers:    map[string]string{"Authorization": "Bearer fixture-access"},
	}
	config, err := spec.ToolConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config["type"] != "mcp_server" || config["credential"] != "gemini-production" {
		t.Fatalf("unexpected config: %#v", config)
	}
	if config["url"] != spec.URL {
		t.Fatalf("unexpected url: %#v", config["url"])
	}
	headers, ok := config["headers"].(map[string]string)
	if !ok || headers["Authorization"] != "Bearer fixture-access" {
		t.Fatalf("unexpected headers: %#v", config["headers"])
	}
	spec.Headers["Authorization"] = "changed"
	if headers["Authorization"] != "Bearer fixture-access" {
		t.Fatal("tool config aliases caller headers")
	}
}

func TestGeminiMCPRejectsSSEAndURLCredentials(t *testing.T) {
	for _, spec := range []GeminiMCPServer{
		{Name: "workspace_tools", URL: "https://mcp.example.test/mcp?token=fixture"},
		{Name: "workspace_tools", URL: "https://user:pass@mcp.example.test/mcp"},
		{Name: "workspace-tools", URL: "https://mcp.example.test/mcp"},
		{Name: "workspace_tools", URL: "https://mcp.example.test/mcp", Headers: map[string]string{"X-Bad": "line\nfeed"}},
	} {
		if _, err := spec.ToolConfig(); err == nil {
			t.Fatalf("invalid Gemini config accepted: %+v", spec)
		}
	}
}
