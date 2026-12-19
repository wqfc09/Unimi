package mcpendpoint

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type fixture struct{}

func (fixture) Catalog(context.Context) ([]Server, error) {
	return []Server{{ID: "docs", Label: "Docs", Transport: "streamable_http"}}, nil
}

func TestAccessJSONNeverContainsRuntimeToken(t *testing.T) {
	access := Access{Run: "thr_1", Server: "docs", URL: "https://mcp.example.test/mcp", Token: "fixture-secret", ExpiresAt: time.Now().Add(time.Hour)}
	encoded, err := json.Marshal(access)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) == "" || contains(string(encoded), "fixture-secret") || contains(string(encoded), "token") {
		t.Fatalf("runtime token leaked into access JSON: %s", encoded)
	}
}

func contains(value, needle string) bool { return len(needle) > 0 && strings.Contains(value, needle) }
func (fixture) Issue(context.Context, string, string) (Access, error) {
	return Access{Run: "thr_1", Server: "docs", URL: "https://mcp.example.test/mcp", Token: "fixture", ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (fixture) Revoke(context.Context, string) error { return nil }

func TestRoleFixtureAndValidation(t *testing.T) {
	var _ Endpoints = fixture{}
	servers, err := (fixture{}).Catalog(context.Background())
	if err != nil || len(servers) != 1 || servers[0].Validate() != nil {
		t.Fatalf("catalog=%+v err=%v", servers, err)
	}
	access, err := (fixture{}).Issue(context.Background(), "thr_1", "docs")
	if err != nil || access.Validate(time.Now()) != nil {
		t.Fatalf("access=%+v err=%v", access, err)
	}
}

func TestAccessRejectsURLCredentialsAndExpiry(t *testing.T) {
	now := time.Now()
	base := Access{Run: "thr_1", Server: "docs", URL: "https://mcp.example.test/mcp", Token: "fixture", ExpiresAt: now.Add(time.Hour)}
	for _, item := range []Access{
		{Run: base.Run, Server: base.Server, URL: "https://u:p@mcp.example.test/mcp", Token: base.Token, ExpiresAt: base.ExpiresAt},
		{Run: base.Run, Server: base.Server, URL: "https://mcp.example.test/mcp?token=x", Token: base.Token, ExpiresAt: base.ExpiresAt},
		{Run: base.Run, Server: base.Server, URL: base.URL, Token: base.Token, ExpiresAt: now.Add(-time.Second)},
	} {
		if err := item.Validate(now); err == nil {
			t.Fatalf("invalid access accepted: %+v", item)
		}
	}
}
