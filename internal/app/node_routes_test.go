package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
)

func TestPeerExplicitProxy(t *testing.T) {
	address := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+address+"/node", address)
	f.stopA()
	f.allow(t, "read")
	var attempts atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != "only-via-proxy.invalid:17420" {
			w.WriteHeader(403)
			return
		}
		attempts.Add(1)
		dest, err := net.Dial("tcp", address)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer dest.Close()
		client, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		fmt.Fprint(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() { _, _ = io.Copy(dest, buf); _ = dest.Close() }()
		_, _ = io.Copy(client, dest)
	}))
	defer proxy.Close()
	start := func(host string) {
		cfg := fmt.Sprintf("[node]\nid='node_entry_a'\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files']\n[[peers]]\nnode='node_entry_b'\nroute='direct'\nurl='wss://%s/node'\nproxy='%s'\n", host, proxy.URL)
		if err := os.WriteFile(filepath.Join(f.a, "config.toml"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		f.stopA = nodeEntryService(t, f.a, "node_entry_a", filepath.Join(filepath.Dir(f.a), "a-workspace"), ServeOptions{})
	}
	start("only-via-proxy.invalid:17420")
	q := nodeEntryRequest("local.connect", localConnectInput{Node: "node_entry_b"})
	result := nodeEntryLocal(t, f.a, q)
	var view workspaceNode
	if !decodeWorkspaceData(result.Data, &view) || view.Route != "proxy" || view.LatencyMS == nil || !view.Managed || view.Status != "ready" || attempts.Load() != 1 {
		t.Fatal("未经代理完成一次真实握手", result)
	}
	if res, err := CallNode(t.Context(), f.a, "node_entry_b", q); err == nil && res.Err == nil {
		t.Fatal("节点不能代替站主拨号")
	}
	f.stopA()
	start(address)
	denied, err := Call(t.Context(), f.a, q)
	if err != nil || denied.Err == nil {
		t.Fatal("代理拒绝后意外直连", err, denied)
	}
}

func TestLANCandidatesStayOnLink(t *testing.T) {
	networks := []netip.Prefix{netip.MustParsePrefix("192.168.2.3/24"), netip.MustParsePrefix("fd00:7::1/64")}
	for _, host := range []string{"192.168.2.3", "192.168.4.5", "127.0.0.1", "203.0.113.1", "[fd00:8::1]"} {
		if got := lanEndpoints(context.Background(), "wss://"+host+":17420/node", networks); len(got) != 0 {
			t.Fatal(got)
		}
	}
	for _, host := range []string{"192.168.2.4", "[fd00:7::2]"} {
		u := "wss://" + host + ":17420/node"
		if got := lanEndpoints(t.Context(), u, networks); len(got) != 1 || got[0] != u {
			t.Fatal(got)
		}
	}
}

func TestTrafficPolicyOnReusedChannel(t *testing.T) {
	address := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+address+"/node", address)
	f.allow(t, "read")
	f.stopA()
	const header = "[node]\nid='node_entry_a'\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files']\n[topology]\ndefault_server='node_entry_b'\n[[topology.devices]]\nnode='node_entry_b'\nrole='server'\nhome_site='HK'\n"
	start := func(scope string) {
		cfg := header + fmt.Sprintf("[[peers]]\nnode='node_entry_b'\nroute='direct'\nurl='wss://%s/node'\ntraffic=[%s]\n", address, scope)
		if err := os.WriteFile(filepath.Join(f.a, "config.toml"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		f.stopA = nodeEntryService(t, f.a, "node_entry_a", filepath.Join(filepath.Dir(f.a), "a-workspace"), ServeOptions{PeerRouteCandidates: map[string][]string{"node_entry_b": {"wss://" + address + "/other/node", "wss://" + address + "/node"}}})
	}
	start("'control','fetch'")
	read := nodeEntryRequest("fs.read", map[string]any{"path": "unimi://entry-b/project/data.txt"})
	if nodeEntryRemote(t, f.a, read).Data.(map[string]any)["content"] != "seed" {
		t.Fatal("普通取件未成功")
	}
	status := nodeEntryLocal(t, f.a, nodeEntryRequest("local.status", struct{}{})).Data.(map[string]any)
	if status["default_server"] != "node_entry_b" || len(status["devices"].([]any)) != 1 {
		t.Fatal(status)
	}
	var local struct {
		Workspaces []workspaceItem `json:"workspaces"`
	}
	var remote struct {
		Peers []workspaceNode `json:"peers"`
	}
	if !decodeWorkspaceData(nodeEntryLocal(t, f.b, nodeEntryRequest("local.status", struct{}{})).Data, &local) || len(local.Workspaces) != 1 || local.Workspaces[0].Kind != "plain" {
		t.Fatal("来源目录缺少工作区类型", local)
	}
	if !decodeWorkspaceData(status, &remote) || len(remote.Peers) != 1 || len(remote.Peers[0].Workspaces) != 1 || remote.Peers[0].Workspaces[0].Kind != "plain" {
		t.Fatal("授权的远端目录缺少工作区类型", status)
	}
	deny := func(name string) {
		request := read
		request.Name = name
		result, err := CallNode(t.Context(), f.a, "node_entry_b", request)
		if err != nil || result.Err == nil || result.Err.Reason != "traffic_route_unavailable" {
			t.Fatal(name, result, err)
		}
	}
	for _, name := range []string{"fs.transfer_read", "fs.transfer_write", "snapshot.fetch", "unknown.payload"} {
		deny(name)
	}
	f.stopA()
	start("'control'")
	nodeEntryLocal(t, f.a, nodeEntryRequest("local.connect", localConnectInput{Node: "node_entry_b"}))
	deny("fs.read")
	// 来源也检查已认证入站连接，不能只相信调用机选路。
	f.stopA()
	start("'control','fetch'")
	f.stopB()
	cfg := "[node]\nid='node_entry_b'\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files']\n[[peers]]\nnode='node_entry_a'\nroute='reverse'\ntraffic=['control']\n"
	if err := os.WriteFile(filepath.Join(f.b, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{PeerListen: address})
	deny("fs.read")
}

func TestLocalSOCKSOnlyDisconnect(t *testing.T) {
	address := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+address+"/node", address)
	f.allow(t, "read")
	f.stopA()
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	go func() {
		client, err := proxy.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		// 只接受此次回环测试用的匿名 IPv4 CONNECT。
		var request [10]byte
		if _, err = io.ReadFull(client, request[:3]); err != nil || request[0] != 5 || request[1] != 1 || request[2] != 0 {
			return
		}
		if _, err = client.Write([]byte{5, 0}); err != nil {
			return
		}
		if _, err = io.ReadFull(client, request[:]); err != nil || request[1] != 1 || request[3] != 1 {
			return
		}
		dest, err := net.Dial("tcp", address)
		if err != nil {
			return
		}
		defer dest.Close()
		request[1] = 0
		if _, err = client.Write(request[:]); err != nil {
			return
		}
		go func() { _, _ = io.Copy(dest, client); _ = dest.Close() }()
		_, _ = io.Copy(client, dest)
	}()
	cfg := fmt.Sprintf("[node]\nid='node_entry_a'\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files']\n[[peers]]\nnode='node_entry_b'\nroute='direct'\nurl='wss://%s/node'\nproxy='socks5h://%s'\nproxy_only=true\n", address, proxy.Addr())
	if err := os.WriteFile(filepath.Join(f.a, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	start := func() {
		f.stopA = nodeEntryService(t, f.a, "node_entry_a", filepath.Join(filepath.Dir(f.a), "a-workspace"), ServeOptions{})
	}
	start()
	request := nodeEntryRequest("local.connect", localConnectInput{Node: "node_entry_b"})
	result := nodeEntryLocal(t, f.a, request)
	var view workspaceNode
	if !decodeWorkspaceData(result.Data, &view) || view.Route != "proxy" || view.Network == nil || view.Network.Target != address || view.Network.Egress != "unknown" || view.Network.Proxy != "socks5h://"+proxy.Addr().String() || view.Network.Interface == "unknown" {
		t.Fatal(result)
	}
	f.stopA()
	proxy.Close()
	start()
	if result, err := Call(t.Context(), f.a, request); err != nil || result.Err == nil || result.Err.Reason != "proxy_channel_failed" {
		t.Fatal("代理关闭后直连成功", result, err)
	}
}

type routeSecretHost struct{ host.Host }

func (routeSecretHost) ProvideRole(string, any) error             { return nil }
func (routeSecretHost) Principal(context.Context) (string, error) { return "p_owner", nil }

func TestProxyOnlyIndependentEndpoints(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "unimi-route-pair-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	inviter := filepath.Join(root, "inviter")
	address := pairingAddress(t)
	stop := pairingService(t, inviter, "node_primary", address)
	defer stop()
	code, err := Invite(t.Context(), inviter, "route-pair", "https://"+address+"/pair", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`[node]
id="node_joiner"
profile="minimal"
listen="unix"
[[peers]]
node="node_primary"
route="direct"
url="wss://%s/node"
proxy="socks5://127.0.0.1:1080"
proxy_only=true
[plugins]
enabled=["keynode-client"]
[roles]
"secret.backend"="keynode-client"
[plugin.keynode-client]
primary_node="node_primary"
address="https://%s"
`, address, address)
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Join(t.Context(), home, "node_joiner", code); err == nil || errs.Normalize(err).Reason != "pairing_direct_forbidden" {
		t.Fatal(err)
	}
	c, err := config.Parse([]byte(cfg))
	if err != nil {
		t.Fatal(err)
	}
	modules, err := buildPlugins(t.Context(), c.Values(), home, "node_joiner", "", nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer modules[0].Close(t.Context())
	if err := modules[0].Provision(t.Context(), routeSecretHost{}); err != nil {
		t.Fatal(err)
	}
	if _, err := modules[0].(secret.Backend).Get(t.Context(), "secret://test/route"); err == nil || errs.Normalize(err).Reason != "secret_direct_forbidden" {
		t.Fatal(err)
	}
}

// 回环只模拟初始 LAN 通道的线路标识。后续选路、控制通道和两个文件分块走真实调用。
func TestLANOnlyTransferAfterChannelReplacement(t *testing.T) {
	const a, b = "node_entry_a", "node_entry_b"
	const lan = "wss://[fd80:b42a:3d69::51]:17420/node"
	if len(lanEndpoints(t.Context(), lan, localNetworks())) != 0 {
		t.Skip("本机使用了测试保留地址，避免触达实际网络")
	}
	address := pairingAddress(t)
	direct := "wss://" + address + "/node"
	f := setupNodeEntry(t, direct, address)
	f.allow(t, "read")
	f.stopA()
	if err := os.WriteFile(filepath.Join(f.workspace, "data.txt"), make([]byte, files.TransferChunk+1), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := authz.WithPrincipal(t.Context(), authz.Principal{ID: f.principal, Access: authz.Access{Owner: true}})
	state, err := store.Open(ctx, filepath.Join(f.a, "state", "unimi.db"), a)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	rec := obs.New(state.DB(), slog.New(slog.NewJSONHandler(io.Discard, nil)))
	dispatcher := dispatch.New(state.DB(), rec, a, authz.NewDelegations(state, a))
	v := config.Values{Peers: []config.PeerRoute{
		{Node: b, URL: lan, Route: "lan", Traffic: []string{"bulk"}},
		{Node: b, URL: direct, Route: "direct", Traffic: []string{"control"}},
		{Node: b, Route: "reverse", Traffic: []string{"control"}},
	}}
	links, err := newRoutedNodeChannels(ctx, state, f.a, a, dispatcher, rec, nil, v.PeerCandidates(), configuredPaths(v.Peers), b)
	if err != nil {
		t.Fatal(err)
	}
	defer links.close(ctx)
	old, err := links.hub.DialEndpoint(ctx, links.ctx, direct, b, nil, lan, nil)
	if err != nil {
		t.Fatal(err)
	}
	links.mu.Lock()
	links.active[old] = struct{}{}
	links.outbound[b] = old
	links.routeKinds[old] = "lan"
	links.mu.Unlock()
	links.watch(old)
	read := func(offset int64, revision string) nodeCallRequest {
		return nodeCallRequest{Target: b, Request: nodeEntryRequest("fs.transfer_read", files.TransferReadInput{Workspace: "ws_remote", Path: "data.txt", Offset: offset, Revision: revision})}
	}
	first := links.call(ctx, read(0, ""))
	var block files.TransferBlock
	if first.Err != nil || !decodeWorkspaceData(first.Data, &block) || block.Size != files.TransferChunk+1 || block.Revision == "" {
		t.Fatal("首块读取失败", first.Err)
	}
	control, err := links.connectionContext(ctx, b)
	if err != nil || control == old || control.SocketPath().Route != direct {
		t.Fatal("控制请求未换路", err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	next := links.call(ctx, read(files.TransferChunk, block.Revision))
	if next.Err == nil || next.Err.Reason != "lan_not_found" || next.Data != nil {
		t.Fatal("LAN 断开后文件续传未被拒绝", next.Err)
	}
	catalog := links.call(ctx, nodeCallRequest{Target: b, Request: nodeEntryRequest("workspace.list", struct{}{})})
	if catalog.Err != nil {
		t.Fatal("文件停传后控制请求应能继续", catalog.Err)
	}
}
