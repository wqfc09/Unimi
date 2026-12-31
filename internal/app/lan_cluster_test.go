package app

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/config"
)

// 三个独立 Home 通过本机 WSS 检查方向和业务范围。回环直连不模拟物理 LAN 网卡。
func TestLANClusterLoopback(t *testing.T) {
	ctx := t.Context()
	root, err := os.MkdirTemp("/tmp", "unimi-cluster-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	type machine struct{ id, home, addr, project, ws string }
	hk := machine{id: "node_hk", home: filepath.Join(root, "hk"), addr: pairingAddress(t)}
	a := machine{"node_a", filepath.Join(root, "a"), pairingAddress(t), filepath.Join(root, "project-a"), "ws_a"}
	b := machine{"node_b", filepath.Join(root, "b"), pairingAddress(t), filepath.Join(root, "project-b"), "ws_b"}
	const topology = `[topology]
default_server="node_hk"
[[topology.devices]]
node="node_hk"
role="server"
home_site="HK"
[[topology.devices]]
node="node_a"
role="worker"
home_site="home"
[[topology.devices]]
node="node_b"
role="worker"
home_site="home"
`
	start := func(m machine, peers string) func() {
		t.Helper()
		if err := os.MkdirAll(m.home, 0700); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("[node]\nid=%q\nprofile='minimal'\nlisten='unix'\n", m.id) + topology + peers
		if err := os.WriteFile(filepath.Join(m.home, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return nodeEntryService(t, m.home, m.id, m.project, ServeOptions{PeerListen: m.addr})
	}
	pair := func(from, to machine) {
		t.Helper()
		code, err := Invite(ctx, from.home, "join-"+to.id, "https://"+from.addr+"/pair", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Join(ctx, to.home, to.id, code); err != nil {
			t.Fatal(err)
		}
	}
	stopHK := start(hk, `[[peers]]
node="node_a"
route="reverse"
traffic=["control"]
[[peers]]
node="node_b"
route="reverse"
traffic=["control"]
`)
	principal := nodeEntryLocal(t, hk.home, op.Request{Name: "hub.overview"}).Data.(map[string]any)["principal"]
	pair(hk, a)
	pair(hk, b)
	startWorker := func(m, other machine) {
		t.Helper()
		if err := os.Mkdir(m.project, 0700); err != nil {
			t.Fatal(err)
		}
		start(m, fmt.Sprintf(`[[peers]]
node="node_hk"
route="direct"
url="wss://%s/node"
keep_connected=true
traffic=["control"]
[[peers]]
node=%q
route="direct"
url="wss://%s/node"
traffic=["control","bulk"]
[[peers]]
node=%q
route="reverse"
traffic=["control","bulk"]
`, hk.addr, other.id, other.addr, other.id))
		req := nodeEntryRequest("workspace.register", map[string]any{"workspace": m.ws, "label": m.ws, "kind": "plain", "node": m.id, "path": ".", "path_name": "project"})
		req.IdempotencyKey = "register-" + m.id
		nodeEntryLocal(t, m.home, req)
	}
	startWorker(a, b)
	pair(a, b)
	startWorker(b, a)
	allow := func(source, reader machine, actions []string) {
		t.Helper()
		nodeEntryLocal(t, source.home, nodeEntryRequest("authz.delegation.set", map[string]any{"delegate_node": reader.id, "principal": principal, "workspace": source.ws, "allow": actions}))
	}
	allow(a, b, []string{"read"})
	allow(b, a, []string{"read"})

	status := func(m machine) map[string]workspaceNode {
		t.Helper()
		var view struct {
			Default string `json:"default_server"`
			Devices []config.Device
			Peers   []workspaceNode
		}
		result := nodeEntryLocal(t, m.home, op.Request{Name: "local.status"})
		if !decodeWorkspaceData(result.Data, &view) || view.Default != hk.id || len(view.Devices) != 3 || len(view.Peers) != 2 {
			t.Fatal(m.id, view)
		}
		for _, device := range view.Devices {
			if device.Node == hk.id && device.Role == "server" && device.HomeSite == "HK" {
				continue
			}
			if (device.Node != a.id && device.Node != b.id) || device.Role != "worker" || device.HomeSite != "home" {
				t.Fatal(device)
			}
		}
		peers := map[string]workspaceNode{}
		for _, p := range view.Peers {
			peers[p.Node] = p
		}
		return peers
	}
	for deadline := time.Now().Add(8 * time.Second); ; {
		peers := status(hk)
		if peers[a.id].Online && peers[b.id].Online && peers[a.id].Route == "reverse" && peers[b.id].Route == "reverse" {
			for _, peer := range peers {
				if len(peer.Workspaces) != 0 {
					t.Fatal("服务端看到了未授权目录", peer)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("工作机未同时接入", peers)
		}
		time.Sleep(50 * time.Millisecond)
	}
	fromA := NodeDirectory{Home: b.home, Node: a.id, Workspace: a.ws}
	fromB := NodeDirectory{Home: a.home, Node: b.id, Workspace: b.ws}
	dataA := bytes.Repeat([]byte{0, 1, 255}, 110003)
	dataB := bytes.Repeat([]byte{255, 0, 2}, 120007)
	if err := os.WriteFile(filepath.Join(a.project, "sample.bin"), dataA, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.project, "sample.bin"), dataB, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	done := make(chan error, 2)
	go func() { done <- fromA.Get(ctx, "sample.bin", out, "to-b") }()
	go func() { done <- fromB.Get(ctx, "sample.bin", out, "to-a") }()
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for path, want := range map[string][]byte{"to-a": dataB, "to-b": dataA} {
		got, err := out.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal(path, len(got), err)
		}
	}
	for _, pair := range [][2]machine{{a, b}, {b, a}} {
		m, other := pair[0], pair[1]
		peers := status(m)
		link := peers[other.id]
		if peers[hk.id].Route != "direct" || link.Route != "direct" || link.Network == nil || link.Network.Target != other.addr || len(link.Workspaces) != 1 || link.Workspaces[0].Workspace != other.ws {
			t.Fatal(m.id, peers)
		}
		var blocks int
		err := nodeEntryDB(t, m.home).QueryRow("SELECT count(*) FROM op_log WHERE name='fs.transfer_read' AND via_node=? AND target=? AND code IS NULL", other.id, m.ws).Scan(&blocks)
		if err != nil || blocks != 2 {
			t.Fatal(m.id, blocks, err)
		}
	}
	var hkFiles int
	if err := nodeEntryDB(t, hk.home).QueryRow("SELECT count(*) FROM op_log WHERE name LIKE 'fs.%'").Scan(&hkFiles); err != nil || hkFiles != 0 {
		t.Fatal("协调端出现文件调用", hkFiles, err)
	}
	t.Logf("回环 WSS，两条控制回连。A → B %d 字节，B → A %d 字节，HK 文件调用 %d", len(dataA), len(dataB), hkFiles)
	stopHK()
	reader, err := fromB.OpenReader(ctx, "sample.bin")
	if err != nil {
		t.Fatal(err)
	}
	allow(b, a, []string{})
	if n, err := reader.ReadAt(make([]byte, 4), 0); n != 0 || !errors.Is(err, os.ErrPermission) {
		t.Fatal("旧句柄仍可取件", n, err)
	}
	if got, _, err := fromA.ReadRange(ctx, "sample.bin", 0, 4); err != nil || !bytes.Equal(got, dataA[:4]) {
		t.Fatal("反向独立授权失效", err)
	}
	allow(a, b, []string{})
	if _, _, err := fromA.ReadRange(ctx, "sample.bin", 0, 4); !errors.Is(err, os.ErrPermission) {
		t.Fatal("反向撤权未生效", err)
	}
}
