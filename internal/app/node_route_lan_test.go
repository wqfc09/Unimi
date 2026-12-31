package app

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestNodeLANBeforeReverseAndHandshakeFallback(t *testing.T) {
	const a, b = "node_entry_a", "node_entry_b"
	address := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+address+"/node", address)
	f.stopA()
	f.stopB()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// 第一个地址接受 TCP，但提供其他公钥。第二个地址才是真正的目标。
	var attempts atomic.Int32
	wrong := httptest.NewUnstartedServer(http.NotFoundHandler())
	wrong.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		attempts.Add(1)
		return nil, nil
	}}
	wrong.StartTLS()
	defer wrong.Close()
	inbound := make(chan *peer.Channel, 1)
	start := func(home, node string, routes map[string][]string) (*nodeChannels, *httptest.Server) {
		t.Helper()
		state, err := store.Open(ctx, filepath.Join(home, "state", "unimi.db"), node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = state.Close() })
		// 已有入站回连只承载控制请求。回环 direct 用于验证业务过滤与回退顺序。
		var policies []config.PeerRoute
		if node == a {
			policies = append(policies, config.PeerRoute{Node: b, Route: "reverse", Traffic: []string{"control"}})
			for _, addr := range routes[b] {
				policies = append(policies, config.PeerRoute{Node: b, Route: "direct", URL: addr, Traffic: []string{"control", "fetch", "bulk"}})
			}
		}
		links, err := newRoutedNodeChannels(ctx, state, home, node, nil, nil, nil, routes, configuredPaths(policies), b)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = links.close(context.Background()) })
		_, key, err := selfPairing(ctx, state, home)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := key.TLSCertificate()
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewUnstartedServer(links.hub.Handler(func(ch *peer.Channel) {
			links.register(ch)
			if node == a {
				inbound <- ch
			}
		}))
		server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
		server.StartTLS()
		t.Cleanup(server.Close)
		return links, server
	}
	right, sb := start(f.b, b, nil)
	left, sa := start(f.a, a, map[string][]string{b: {"wss://" + wrong.Listener.Addr().String() + "/node", "wss://" + sb.Listener.Addr().String() + "/node"}})
	back, err := right.hub.Dial(ctx, "wss://"+sa.Listener.Addr().String()+"/node", a)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	var reverse *peer.Channel
	select {
	case reverse = <-inbound:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	direct, err := left.connectionFor(ctx, b, "bulk")
	if err != nil || direct == reverse || attempts.Load() != 1 {
		t.Fatal("expected authenticated direct route after wrong key", err, attempts.Load())
	}
	if next, err := left.connectionContext(ctx, b); err != nil || next != direct || attempts.Load() != 1 {
		t.Fatal("active direct channel was replaced", err)
	}
	if next, err := left.connectionFor(ctx, b, "fetch"); err != nil || next != direct {
		t.Fatal("回连先到后普通取件没有复用获准直连", err)
	}
	sb.Close()
	_ = direct.Close()
	for i := 0; i < 2; i++ {
		if next, err := left.connectionContext(ctx, b); err != nil || next != reverse {
			t.Fatal("configured reverse channel was not preserved", err)
		}
	}
	if attempts.Load() != 2 {
		t.Fatal("failed direct handshake repeated during cooldown", attempts.Load())
	}
	for _, class := range []string{"fetch", "bulk"} {
		if ch, err := left.connectionFor(ctx, b, class); err == nil || ch != nil {
			t.Fatal("回连冷却期间正文走了控制线路", class)
		}
	}
	if attempts.Load() != 4 {
		t.Fatal("回连冷却阻止了独立的数据线路重试", attempts.Load())
	}
}

// 只改变来宾可见的前缀，模拟同一对端在 NAT 和镜像模式下的候选过滤。
func TestWSLGuestLANPrefixes(t *testing.T) {
	const endpoint = "wss://192.168.50.10:17420/node"
	for _, tt := range []struct {
		prefix string
		want   int
	}{
		{"172.28.64.20/20", 0},
		{"192.168.50.20/32", 0},
		{"192.168.50.20/24", 1},
	} {
		got := lanEndpoints(t.Context(), endpoint, []netip.Prefix{netip.MustParsePrefix(tt.prefix)})
		if len(got) != tt.want {
			t.Fatal(tt.prefix, got)
		}
	}
}

// 模拟默认 NAT 的连接方向。只有接收端监听，另一端保持出站，双方均限制为控制请求。
func TestWSLControlOnly(t *testing.T) {
	addr := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+addr+"/node", addr)
	f.allow(t, "read")
	f.stopA()
	f.stopB()
	start := func(home, node, project, listen, peer string) {
		t.Helper()
		body := "[node]\nid='" + node + "'\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files']\n[listen]\npeer='" + listen + "'\nclient=''\n[[peers]]\ntraffic=['control']\n" + peer + "\n"
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		nodeEntryService(t, home, node, project, ServeOptions{})
	}
	const a, b = "node_entry_a", "node_entry_b"
	start(f.a, a, filepath.Join(filepath.Dir(f.a), "a-workspace"), addr, "node='node_entry_b'\nroute='reverse'")
	start(f.b, b, f.workspace, "", "node='node_entry_a'\nroute='direct'\nurl='wss://"+addr+"/node'\nkeep_connected=true")
	for _, side := range []struct{ home, target, route string }{{f.a, b, "reverse"}, {f.b, a, "direct"}} {
		for deadline := time.Now().Add(6 * time.Second); ; {
			res := nodeEntryLocal(t, side.home, nodeEntryRequest("local.status", struct{}{}))
			var status struct{ Peers []workspaceNode }
			if !decodeWorkspaceData(res.Data, &status) || len(status.Peers) != 1 {
				t.Fatal(res)
			}
			p := status.Peers[0]
			if p.Node == side.target && p.Route == side.route && p.Online {
				if side.target == b && (p.Status != "ready" || len(p.Workspaces) != 1) {
					t.Fatal("已授权目录无法沿回连读取", p)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("未建立控制连接", p)
			}
			time.Sleep(50 * time.Millisecond)
		}
		for _, name := range []string{"fs.read", "fs.transfer_read"} {
			req := nodeEntryRequest(name, map[string]string{"workspace": "ws_remote", "path": "data.txt"})
			res, err := CallNode(t.Context(), side.home, side.target, req)
			if err != nil || res.Err == nil || res.Err.Reason != "traffic_route_unavailable" || res.Data != nil {
				t.Fatal(side.route, name, err, res)
			}
		}
	}
}
