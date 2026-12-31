package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
)

func TestWorkHandoffAcrossPairedNodes(t *testing.T) {
	a, b, c, client := pairingAddress(t), pairingAddress(t), pairingAddress(t), pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+b+"/node", b)
	f.allow(t, "read", "write")
	key, err := IssueClientKey(t.Context(), f.a, authz.TokenIssueOptions{Label: "handoff", RunProfile: "default", ExpiresAt: time.Now().Add(time.Hour), Scopes: []authz.TokenScope{{Node: "node_entry_a", Risk: []op.Risk{op.RiskRead, op.RiskWrite, op.RiskExec}}}})
	if err != nil {
		t.Fatal(err)
	}
	f.stopA()
	root := filepath.Dir(f.a)
	home, dir := filepath.Join(root, "c"), filepath.Join(root, "c-workspace")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`[node]
id="node_entry_a"
profile="minimal"
listen="unix"
[plugins]
enabled=["files","cloud-env"]
[[plugin.cloud-env.bindings]]
id="src"
client="%[1]s"
node="node_entry_b"
workspace="ws_remote"
[[plugin.cloud-env.bindings]]
id="dst"
client="%[1]s"
node="node_entry_c"
workspace="ws_remote"
`, key.Client.ID)
	if err := os.WriteFile(filepath.Join(f.a, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	start := func() {
		f.stopA = nodeEntryService(t, f.a, "node_entry_a", filepath.Join(root, "a-workspace"), ServeOptions{PeerListen: a, ClientListen: client, PeerRoutes: map[string]string{"node_entry_b": "wss://" + b + "/node", "node_entry_c": "wss://" + c + "/node"}})
		face := &clientFaceFixture{home: f.a, address: client}
		cookie := face.login(t)
		for _, id := range []string{"src", "dst"} {
			raw, _ := json.Marshal(nodeEntryRequest("env.set", map[string]any{"id": id, "enabled": true}))
			if _, res, _ := face.do(t, http.MethodPost, "/api/invoke", raw, cookie, nil); res.Err != nil {
				t.Fatal(res.Err)
			}
		}
	}
	start()
	code, err := Invite(t.Context(), f.a, "handoff-pair", "https://"+a+"/pair", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Join(t.Context(), home, "node_entry_c", code); err != nil {
		t.Fatal(err)
	}
	nodeEntryService(t, home, "node_entry_c", dir, ServeOptions{PeerListen: c})
	register := nodeEntryRequest("workspace.register", map[string]any{"workspace": "ws_remote", "label": "Replica", "kind": "plain", "node": "node_entry_c", "path": ".", "path_name": "project"})
	register.IdempotencyKey = "register-replica"
	nodeEntryLocal(t, home, register)
	nodeEntryLocal(t, home, nodeEntryRequest("authz.delegation.set", map[string]any{"delegate_node": "node_entry_a", "principal": f.principal, "workspace": "ws_remote", "allow": []string{"read"}}))
	db := nodeEntryDB(t, f.a)
	if _, err = db.Exec(`CREATE TABLE captured(work TEXT,plan TEXT);
 CREATE TRIGGER capture_plan AFTER INSERT ON work_plan BEGIN INSERT INTO captured VALUES(NEW.work,NEW.plan); END;`); err != nil {
		t.Fatal(err)
	}
	session := (&mcpFixture{address: client}).connect(t, key.Key, "2026-07-28")
	call := func(name string, args any) map[string]any {
		t.Helper()
		return requireMCPResult(t, mcpCall(t, session, name, args)).Data.(map[string]any)
	}
	submit := map[string]any{"id": "src", "idempotency_key": "one", "steps": []any{
		map[string]any{"tool": "files_write", "args": map[string]any{"path": "once.txt", "revision": "", "content": "same"}},
		map[string]any{"tool": "files_read", "args": map[string]any{"path": "once.txt"}},
	}}
	id := call("work_batchrun", submit)["work"].(string)
	claim := map[string]any{"id": "src", "work": id}
	if got := call("work_wait", claim); got["state"] != "succeeded" {
		t.Fatal(got)
	}
	f.stopA()
	f.stopB()
	// 复现入口在原节点写入确认、下一步意图尚未落库时中断的持久状态。
	for _, q := range []string{"UPDATE work SET state='running',result=NULL,ended_at=NULL WHERE id=?", "DELETE FROM work_attempt WHERE work=? AND ordinal=2", "INSERT INTO work_plan(work,plan) SELECT work,plan FROM captured WHERE work=?"} {
		if _, err = db.Exec(q, id); err != nil {
			t.Fatal(err)
		}
	}
	start()
	session = (&mcpFixture{address: client}).connect(t, key.Key, "2026-07-28")
	status := call("work_status", claim)
	if status["state"] != "unknown" {
		t.Fatal(status)
	}
	in := workHandoffInput{Work: id, Source: "src", Target: "dst", Version: int64(status["version"].(float64))}
	handoff := func() op.Result {
		t.Helper()
		result, err := Call(t.Context(), f.a, nodeEntryRequest("work.handoff", in))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	path := filepath.Join(dir, "once.txt")
	if err := os.WriteFile(path, []byte("diff"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := handoff(); got.Err == nil || got.Err.Reason != "handoff_replica_mismatch" {
		t.Fatal("接受错误副本或前置检查失败", got.Err)
	}
	if err := os.WriteFile(path, []byte("same"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := handoff(); got.Err != nil {
		t.Fatal(got.Err)
	}
	final := call("work_wait", claim)
	if final["id"] != id || final["state"] != "succeeded" || !strings.Contains(fmt.Sprint(final["result"]), "same") {
		t.Fatal(final)
	}
	if got := handoff(); got.Err == nil || got.Err.Reason != "handoff_changed" {
		t.Fatal("重复接管", got.Err)
	}
	if got := mcpCall(t, session, "work_status", map[string]any{"id": "dst", "work": id}); got.Err == nil {
		t.Fatal("候选绑定可管理原任务")
	}
	var node string
	var generation, count int64
	if err := db.QueryRow(`SELECT json_extract(intent,'$.executor'),json_extract(intent,'$.generation'),(SELECT count(*) FROM work_attempt WHERE work=?) FROM work_attempt WHERE work=? AND ordinal=2`, id, id).Scan(&node, &generation, &count); err != nil || node != "node_entry_c" || generation != in.Version+1 || count != 2 {
		t.Fatal(node, generation, count, err)
	}
}
