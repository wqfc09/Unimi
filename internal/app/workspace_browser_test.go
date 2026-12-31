package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
)

func TestWorkspaceBrowserReverseRoundTrip(t *testing.T) {
	addr := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+addr+"/node", addr)
	f.stopA()
	f.stopB()
	local := filepath.Join(filepath.Dir(f.a), "a-workspace")
	for _, item := range []struct{ home, node, peers string }{
		{f.a, "node_entry_a", "node='node_entry_b'\nroute='reverse'"},
		{f.b, "node_entry_b", fmt.Sprintf("node='node_entry_a'\nroute='direct'\nurl='wss://%s/node'\nkeep_connected=true", addr)},
	} {
		body := "[node]\nid='" + item.node + "'\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files']\n[[peers]]\n" + item.peers + "\n"
		if err := os.WriteFile(filepath.Join(item.home, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	browser := &clientFaceFixture{home: f.a, address: pairingAddress(t)}
	f.stopA = nodeEntryService(t, f.a, "node_entry_a", local, ServeOptions{PeerListen: addr, ClientListen: browser.address})
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{})
	req := nodeEntryRequest("workspace.register", map[string]any{"workspace": "ws_local", "label": "Remote project", "kind": "plain", "node": "node_entry_a", "path": ".", "path_name": "project"})
	req.IdempotencyKey = "register-local"
	nodeEntryLocal(t, f.a, req)
	if err := os.WriteFile(filepath.Join(local, "data.txt"), []byte("同名本机"), 0600); err != nil {
		t.Fatal(err)
	}
	cookie := browser.login(t)
	catalog := func() []workspaceNode {
		t.Helper()
		status, result, _ := browser.do(t, "GET", "/api/workspaces", nil, cookie, nil)
		if status != 200 || result.Err != nil {
			t.Fatal("catalog", status, result.Err)
		}
		var data struct{ Nodes []workspaceNode }
		raw, _ := json.Marshal(result.Data)
		if json.Unmarshal(raw, &data) != nil || len(data.Nodes) != 2 || len(data.Nodes[0].Workspaces) != 1 {
			t.Fatalf("bad catalog %s", raw)
		}
		return data.Nodes
	}
	if got := catalog()[1].Workspaces; len(got) != 0 {
		t.Fatal("ungranted", got)
	}
	f.allow(t, "read", "write")
	waitRemote := func() {
		t.Helper()
		for deadline := time.Now().Add(6 * time.Second); ; {
			n := catalog()[1]
			if n.Online && len(n.Workspaces) == 1 && n.Workspaces[0].Writable {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("no reverse route", n)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitRemote()
	expectPeer := func(home, target, status, workspace string, writable bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; {
			result := nodeEntryLocal(t, home, op.Request{Name: "local.status"})
			var view struct{ Peers []workspaceNode }
			if !decodeWorkspaceData(result.Data, &view) || len(view.Peers) != 1 {
				t.Fatal("local directory", result)
			}
			peer := view.Peers[0]
			if peer.Node == target && peer.Status == status && peer.Online == (status != "offline") && peer.LastSeen != nil {
				if workspace == "" && len(peer.Workspaces) == 0 ||
					len(peer.Workspaces) == 1 && peer.Workspaces[0].Workspace == workspace && peer.Workspaces[0].Writable == writable {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected %s %s, got %+v", status, workspace, peer)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	expectPeer(f.a, "node_entry_b", "ready", "ws_remote", true)
	expectPeer(f.b, "node_entry_a", "denied", "", false)
	principal := nodeEntryLocal(t, f.b, op.Request{Name: "hub.overview"}).Data.(map[string]any)["principal"]
	nodeEntryLocal(t, f.a, nodeEntryRequest("authz.delegation.set", map[string]any{"delegate_node": "node_entry_b", "principal": principal, "workspace": "ws_local", "allow": []string{"read"}}))
	expectPeer(f.b, "node_entry_a", "ready", "ws_local", false)
	invoke := func(name string, args map[string]any) op.Result {
		t.Helper()
		q := nodeEntryRequest(name, args)
		if name == "fs.write" {
			q.IdempotencyKey = "save-" + fmt.Sprint(args["content"])
		}
		body, _ := json.Marshal(q)
		status, r, _ := browser.do(t, "POST", "/api/workspaces/invoke?target=node_entry_b&workspace=ws_remote", body, cookie, nil)
		if status != 200 {
			t.Fatal(status, r.Err)
		}
		return r
	}
	list := invoke("fs.list", map[string]any{"path": "."})
	if list.Err != nil || list.Data.([]any)[0].(map[string]any)["path"] != "data.txt" {
		t.Fatal("list", list)
	}
	read := invoke("fs.read", map[string]any{"path": "data.txt"})
	if read.Err != nil || read.Data.(map[string]any)["content"] != "seed" {
		t.Fatal("read", read)
	}
	args := map[string]any{"path": "data.txt", "content": "原机已保存", "if_revision": read.Data.(map[string]any)["revision"]}
	saved := invoke("fs.write", args)
	if saved.Err != nil {
		t.Fatal(saved.Err)
	}
	receipt := invoke("op.status", map[string]any{"op": saved.Op})
	if receipt.Err != nil || receipt.Data.(map[string]any)["id"] != string(saved.Op) {
		t.Fatal(receipt)
	}
	mismatched, _ := json.Marshal(nodeEntryRequest("op.status", map[string]any{"op": saved.Op}))
	_, other, _ := browser.do(t, "POST", "/api/workspaces/invoke?target=node_entry_b&workspace=ws_local", mismatched, cookie, nil)
	if other.Err == nil || other.Err.Reason != "operation_workspace_mismatch" {
		t.Fatal("wrong workspace receipt", other)
	}
	args["content"] = "冲突"
	if r := invoke("fs.write", args); r.Err == nil || r.Err.Code != errs.Conflict {
		t.Fatal("stale write", r)
	}
	for dir, want := range map[string]string{local: "同名本机", f.workspace: "原机已保存"} {
		got, err := os.ReadFile(filepath.Join(dir, "data.txt"))
		if err != nil || string(got) != want {
			t.Fatal(dir, err, string(got))
		}
	}
	data := bytes.Repeat([]byte{0xff, 0x1, 0x0}, 110000)
	if err := os.WriteFile(filepath.Join(f.workspace, "source.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"source":{"node":"node_entry_b","workspace":"ws_remote","path":"source.bin"},"destination":{"node":"node_entry_a","workspace":"ws_local","path":"copy.bin"},"if_revision":""}`)
	status, transferred, _ := browser.do(t, "POST", "/api/workspaces/transfer", body, cookie, nil)
	if status != 200 || transferred.Err != nil {
		t.Fatal("copy", status, transferred.Err)
	}
	if got, err := os.ReadFile(filepath.Join(local, "copy.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatal("copied content", err)
	}
	f.allow(t)
	expectPeer(f.a, "node_entry_b", "denied", "", false)
	if r := invoke("fs.read", map[string]any{"path": "data.txt"}); r.Err == nil {
		t.Fatal("revoked workspace still readable")
	}
	f.allow(t, "read", "write")
	waitRemote()
	f.stopB()
	expectPeer(f.a, "node_entry_b", "offline", "", false)
	if r := invoke("fs.read", map[string]any{"path": "data.txt"}); r.Err == nil {
		t.Fatal("offline fell back to local file")
	}
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{})
	expectPeer(f.a, "node_entry_b", "ready", "ws_remote", true)
	if status, _, _ := browser.do(t, "GET", "/api/workspaces", nil, cookie, map[string]string{"Authorization": "Bearer " + cookie.Value}); status != http.StatusForbidden {
		t.Fatal("non-browser accepted", status)
	}
}
