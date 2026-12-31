package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
)

func TestDevelopmentMCPReverseReview(t *testing.T) {
	addr := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+addr+"/node", addr)
	issue := func(label string) ClientKeyResponse {
		t.Helper()
		key, err := IssueClientKey(context.Background(), f.a, authz.TokenIssueOptions{
			Label: label, RunProfile: "default", ExpiresAt: time.Now().Add(time.Hour),
			Scopes: []authz.TokenScope{{Node: "node_entry_a", Risk: []op.Risk{op.RiskRead, op.RiskWrite}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	agent, other := issue("developer"), issue("other")
	f.stopA()
	f.stopB()
	for home, config := range map[string]string{
		f.a: fmt.Sprintf(`[node]
id='node_entry_a'
profile='minimal'
listen='unix'
[plugins]
enabled=['files','development']
[plugin.development]
node='node_entry_b'
workspace='ws_remote'
client='%s'
paths=['data.txt','alias.txt']
[[peers]]
node='node_entry_b'
route='reverse'
`, agent.Client.ID),
		f.b: fmt.Sprintf(`[node]
id='node_entry_b'
profile='minimal'
listen='unix'
[plugins]
enabled=['files']
[[peers]]
node='node_entry_a'
route='direct'
url='wss://%s/node'
keep_connected=true
`, addr),
	} {
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.workspace, "private.txt"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private.txt", filepath.Join(f.workspace, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	browser := &clientFaceFixture{home: f.a, address: pairingAddress(t)}
	f.stopA = nodeEntryService(t, f.a, "node_entry_a", filepath.Join(filepath.Dir(f.a), "a-workspace"), ServeOptions{PeerListen: addr, ClientListen: browser.address})
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{})
	f.allow(t, "read", "write")
	mcp := &mcpFixture{address: browser.address}
	client := mcp.connect(t, agent.Key, "2026-07-28")
	scope := requireMCPResult(t, mcpCall(t, client, "dev_context", map[string]any{})).Data.(map[string]any)
	paths := scope["paths"].([]any)
	if scope["node"] != "node_entry_b" || scope["workspace"] != "ws_remote" || len(paths) != 2 || paths[0] != "data.txt" {
		t.Fatal("unexpected development scope", scope)
	}
	path := map[string]any{"path": "data.txt"}
	read := mcpCall(t, client, "dev_read", path)
	for deadline := time.Now().Add(6 * time.Second); read.Err != nil && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
		read = mcpCall(t, client, "dev_read", path)
	}
	file := requireMCPResult(t, read).Data.(map[string]any)
	revision, _ := file["revision"].(string)
	if file["content"] != "seed" || revision == "" {
		t.Fatal("remote read", file)
	}
	if r := mcpCall(t, client, "dev_read", map[string]any{"path": "private.txt"}); r.Err == nil {
		t.Fatal("read outside configured paths")
	}
	if r := mcpCall(t, client, "dev_read", map[string]any{"path": "alias.txt"}); r.Err == nil {
		t.Fatal("followed a link outside configured paths")
	}
	proposal := requireMCPResult(t, mcpCall(t, client, "dev_propose", map[string]any{
		"path": "data.txt", "revision": revision, "content": "已审阅", "summary": "更新示例",
	})).Data.(map[string]any)
	id, _ := proposal["id"].(string)
	if id == "" || proposal["check"] == nil {
		t.Fatal("proposal missing id or check", proposal)
	}
	decision := map[string]any{"id": id, "decision": "apply"}
	if r := mcpCall(t, client, "op.invoke", map[string]any{"name": "dev.decide", "args": decision, "idempotency_key": "agent-apply"}); r.Err == nil {
		t.Fatal("agent approved its own proposal")
	}
	if r := mcpInvoke(t, client, "fs.read", map[string]any{"path": "."}); r.Err == nil {
		t.Fatal("development client gained host access")
	}
	cookie := browser.login(t)
	invoke := func(name string, args map[string]any) any {
		t.Helper()
		req := nodeEntryRequest(name, args)
		if name == "dev.decide" {
			req.IdempotencyKey = "owner-apply"
		}
		body, _ := json.Marshal(req)
		status, r, _ := browser.do(t, http.MethodPost, "/api/invoke", body, cookie, nil)
		if status != http.StatusOK || r.Err != nil {
			t.Fatal(name, status, r.Err)
		}
		return r.Data
	}
	review := invoke("dev.review", map[string]any{}).(map[string]any)
	proposals := review["proposals"].([]any)
	if len(proposals) != 1 {
		t.Fatal("expected one pending proposal", review)
	}
	pending := proposals[0].(map[string]any)
	if pending["id"] != id || pending["before"] != "seed" || pending["after"] != "已审阅" {
		t.Fatal("wrong review content", pending)
	}
	assertRemote := func(want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(f.workspace, "data.txt"))
		if err != nil || string(got) != want {
			t.Fatal("remote disk", string(got), err)
		}
	}
	assertRemote("seed")
	invoke("dev.decide", decision)
	assertRemote("已审阅")
	checkReceipt := func(id any, state string) {
		t.Helper()
		overview := requireMCPResult(t, mcpCall(t, client, "dev_context", map[string]any{})).Data.(map[string]any)
		r := overview["receipts"].([]any)
		if len(r) != 1 || r[0].(map[string]any)["state"] != state || r[0].(map[string]any)["id"] != id {
			t.Fatalf("receipt mismatch %v", r)
		}
	}
	checkReceipt(id, "applied")
	latest := requireMCPResult(t, mcpCall(t, client, "dev_read", path)).Data.(map[string]any)
	stale := requireMCPResult(t, mcpCall(t, client, "dev_propose", map[string]any{"path": "data.txt", "revision": latest["revision"], "content": "旧方案", "summary": "并发更改"})).Data.(map[string]any)
	if err := os.WriteFile(filepath.Join(f.workspace, "data.txt"), []byte("本地新改动"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(nodeEntryRequest("dev.decide", map[string]any{"id": stale["id"], "decision": "apply"}))
	_, conflict, _ := browser.do(t, http.MethodPost, "/api/invoke", raw, cookie, nil)
	if conflict.Err == nil || conflict.Err.Reason != "revision_mismatch" {
		t.Fatal("expected stale approval conflict", conflict.Err)
	}
	assertRemote("本地新改动")
	invoke("dev.decide", map[string]any{"id": stale["id"], "decision": "reject"})

	checkReceipt(stale["id"], "rejected")
	second := mcp.connect(t, other.Key, "2026-07-28")
	catalog, err := second.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range catalog.Tools {
		if tool.Name == "dev_read" {
			t.Fatal("unrelated client discovered development tools")
		}
	}
	if r := mcpInvoke(t, second, "dev.read", path); r.Err == nil {
		t.Fatal("another client inherited development access")
	}
}
