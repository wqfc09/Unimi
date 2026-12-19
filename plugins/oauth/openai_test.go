package oauth

import (
	"reflect"
	"strings"
	"testing"
)

func TestOpenAIHostedServerURLConfig(t *testing.T) {
	spec := OpenAIHostedMCP{ServerLabel: "unimi", ServerURL: "https://mcp.example.test/mcp", RequireApproval: "always"}
	config, err := spec.ToolConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"type": "mcp", "server_label": "unimi", "server_url": spec.ServerURL, "require_approval": "always"}
	if !reflect.DeepEqual(config, want) {
		t.Fatalf("config=%#v want=%#v", config, want)
	}
}

func TestOpenAIHostedConnectorKeepsAuthorizationOutOfURL(t *testing.T) {
	spec := OpenAIHostedMCP{ServerLabel: "gdrive", ConnectorID: "google_drive", Authorization: "short-lived-fixture"}
	config, err := spec.ToolConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config["connector_id"] != spec.ConnectorID || config["authorization"] != spec.Authorization {
		t.Fatalf("config=%#v", config)
	}
	if strings.Contains(spec.ServerURL, spec.Authorization) {
		t.Fatal("authorization leaked into server URL")
	}
	for _, invalid := range []OpenAIHostedMCP{
		{ServerLabel: "x", ServerURL: "https://mcp.example.test/mcp?token=secret"},
		{ServerLabel: "x", ConnectorID: "google_drive"},
		{ServerLabel: "x", ServerURL: "https://mcp.example.test/mcp", ConnectorID: "google_drive"},
	} {
		if _, err := invalid.ToolConfig(); err == nil {
			t.Fatalf("invalid config accepted: %#v", invalid)
		}
	}
}

func TestOpenAISelfManagedRuntimeServerUsesHeaders(t *testing.T) {
	spec := OpenAISelfManagedMCP{Name: "unimi", URL: "https://node.example.test/mcp", Headers: map[string]string{"authorization": "Bearer fixture-token"}}
	server, err := spec.RuntimeServer()
	if err != nil {
		t.Fatal(err)
	}
	if server.URL != spec.URL || server.Headers["Authorization"] != "Bearer fixture-token" {
		t.Fatalf("server=%#v", server)
	}
	if _, err := (OpenAISelfManagedMCP{Name: "unimi", URL: "https://node.example.test/mcp?token=fixture"}).RuntimeServer(); err == nil {
		t.Fatal("query credential accepted")
	}
	if _, err := (OpenAISelfManagedMCP{Name: "unimi", URL: "https://node.example.test/mcp", Headers: map[string]string{"Authorization": "Bearer\r\nfixture"}}).RuntimeServer(); err == nil {
		t.Fatal("header newline accepted")
	}
}
