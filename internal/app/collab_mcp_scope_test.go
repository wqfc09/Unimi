package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
)

func TestWorkspaceOnlyMCPKeyUpdatesPlanWithoutGlobalNodeRead(t *testing.T) {
	f := setupMCP(t)
	f.stop()
	configuration := "[node]\nid=\"node_mcp\"\nprofile=\"minimal\"\nlisten=\"unix\"\n[plugins]\nenabled=[\"files\",\"exec\",\"collab\"]\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(configuration), 0600); err != nil {
		t.Fatal(err)
	}
	f.stop = nodeEntryService(t, f.home, "node_mcp", f.workspace, ServeOptions{MCPListen: f.address})
	key := f.issue(t, "workspace-plan", "default", "ws_alpha", op.RiskRead, op.RiskWrite)
	client := f.connect(t, key.Key, "2026-07-28")
	started := requireMCPResult(t, mcpCall(t, client, "session.start", map[string]any{"workspace": "ws_alpha"}))
	session := started.Data.(map[string]any)["session"].(map[string]any)["id"]
	input := map[string]any{
		"workspace": "ws_alpha", "session": session, "goal": "核实当前工作区计划", "state": "active", "expected_version": 0,
		"steps": []map[string]any{{"ordinal": 1, "title": "检查本机权威", "state": "todo"}},
	}
	updated := requireMCPResult(t, mcpCall(t, client, "op.invoke", map[string]any{"name": "plan.update", "args": input, "idempotency_key": "workspace-plan"}))
	plan := updated.Data.(map[string]any)["plan"].(map[string]any)
	if plan["workspace"] != "ws_alpha" || plan["version"] != float64(1) {
		t.Fatalf("workspace-only key plan: %+v", plan)
	}
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"node.list", map[string]any{}},
		{"workspace.status", map[string]any{"workspace": "ws_beta"}},
	} {
		result := mcpInvoke(t, client, call.name, call.args)
		if result.Err == nil || result.Err.Code != errs.PermissionDenied {
			t.Fatalf("workspace key crossed scope through %s: %+v", call.name, result)
		}
	}
	input["workspace"] = "ws_beta"
	denied := mcpCall(t, client, "op.invoke", map[string]any{"name": "plan.update", "args": input, "idempotency_key": "other-workspace-plan"})
	if denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatalf("workspace key updated other workspace plan: %+v", denied)
	}
	local := nodeEntryLocal(t, f.home, nodeEntryRequest("session.start", map[string]any{"workspace": "ws_alpha"}))
	input["workspace"] = "ws_alpha"
	input["session"] = local.Data.(map[string]any)["session"].(map[string]any)["id"]
	request := nodeEntryRequest("plan.update", input)
	request.IdempotencyKey = "cli-workspace-plan"
	localPlan := nodeEntryLocal(t, f.home, request)
	if localPlan.Data.(map[string]any)["plan"].(map[string]any)["workspace"] != "ws_alpha" {
		t.Fatalf("CLI plan update regressed: %+v", localPlan)
	}
}
