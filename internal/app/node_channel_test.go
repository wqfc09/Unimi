package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/store"
)

func nodeEntryService(t *testing.T, home, node, workspace string, options ServeOptions) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeWithOptions(ctx, home, node, workspace, false, options) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(12 * time.Second):
			t.Error("node service cleanup timeout")
		}
	}
	t.Cleanup(stop)
	deadline := time.Now().Add(5 * time.Second)
	for {
		result, err := Call(context.Background(), home, op.Request{Name: "hub.overview"})
		if err == nil && result.Err == nil {
			return stop
		}
		if time.Now().After(deadline) {
			t.Fatal("node service not ready", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func nodeEntryRequest(name string, args any) op.Request {
	raw, _ := json.Marshal(args)
	return op.Request{Name: name, Args: raw}
}
func nodeEntryLocal(t *testing.T, home string, request op.Request) op.Result {
	t.Helper()
	result, err := Call(context.Background(), home, request)
	if err != nil || result.Err != nil {
		t.Fatal("local entry", request.Name, err, result.Err)
	}
	return result
}
func nodeEntryRemote(t *testing.T, home string, request op.Request) op.Result {
	t.Helper()
	result, err := CallNode(context.Background(), home, "node_entry_b", request)
	if err != nil || result.Err != nil {
		t.Fatal("remote entry", request.Name, err, result.Err)
	}
	return result
}

type nodeEntryFixture struct {
	a, b, workspace, principal string
	stopA, stopB               func()
}

func setupNodeEntry(t *testing.T, route string, bAddress string) *nodeEntryFixture {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "unimi-node-entry-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	f := &nodeEntryFixture{a: filepath.Join(root, "a"), b: filepath.Join(root, "b"), workspace: filepath.Join(root, "b-workspace")}
	aWorkspace := filepath.Join(root, "a-workspace")
	for _, path := range []string{aWorkspace, f.workspace} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.workspace, "data.txt"), []byte("seed"), 0600); err != nil {
		t.Fatal(err)
	}
	aAddress := pairingAddress(t)
	f.stopA = nodeEntryService(t, f.a, "node_entry_a", aWorkspace, ServeOptions{PeerListen: aAddress, PeerRoutes: map[string]string{"node_entry_b": route}})
	overview := nodeEntryLocal(t, f.a, op.Request{Name: "hub.overview"})
	f.principal = overview.Data.(map[string]any)["principal"].(string)
	code, err := Invite(context.Background(), f.a, "node-entry-pair", "https://"+aAddress+"/pair", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Join(context.Background(), f.b, "node_entry_b", code); err != nil {
		t.Fatal(err)
	}
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{PeerListen: bAddress})
	register := nodeEntryRequest("workspace.register", map[string]any{"workspace": "ws_remote", "label": "Remote project", "kind": "plain", "node": "node_entry_b", "path": ".", "path_name": "project"})
	register.IdempotencyKey = "register-remote"
	nodeEntryLocal(t, f.b, register)
	return f
}
func (f *nodeEntryFixture) allow(t *testing.T, actions ...string) {
	t.Helper()
	if actions == nil {
		actions = []string{}
	}
	nodeEntryLocal(t, f.b, nodeEntryRequest("authz.delegation.set", map[string]any{"delegate_node": "node_entry_a", "principal": f.principal, "workspace": "ws_remote", "allow": actions}))
}
func nodeEntryDB(t *testing.T, home string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(home, "state", "unimi.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestNodeChannelEntryAuthorizationReadWriteStatus(t *testing.T) {
	address := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+address+"/node", address)
	read := nodeEntryRequest("fs.read", map[string]any{"path": "unimi://entry-b/project/data.txt"})
	denied, err := CallNode(context.Background(), f.a, "node_entry_b", read)
	if err != nil || denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatal("pairing unexpectedly granted project access", err, denied.Err)
	}
	f.allow(t, "read", "write")
	initial := nodeEntryRemote(t, f.a, read)
	data := initial.Data.(map[string]any)
	if data["content"] != "seed" {
		t.Fatal(data)
	}
	write := nodeEntryRequest("fs.write", map[string]any{"path": "unimi://entry-b/project/data.txt", "content": "private_payload_not_for_logs", "if_revision": data["revision"]})
	written := nodeEntryRemote(t, f.a, write)
	status := nodeEntryRemote(t, f.a, nodeEntryRequest("op.status", map[string]any{"op": written.Op}))
	entry := status.Data.(map[string]any)
	if entry["id"] != string(written.Op) || entry["ended_at"] == nil || entry["code"] != nil {
		t.Fatal("target status missing original completed op", entry)
	}
	targetDB := nodeEntryDB(t, f.b)
	var scope, principal, via string
	if err := targetDB.QueryRow(`SELECT target,principal,via_node FROM op_log WHERE id=?`, written.Op).Scan(&scope, &principal, &via); err != nil || scope != "ws_remote" || principal != f.principal || via != "node_entry_a" {
		t.Fatal("target operation lost identity/scope", err)
	}
	content, err := os.ReadFile(filepath.Join(f.workspace, "data.txt"))
	if err != nil || string(content) != "private_payload_not_for_logs" {
		t.Fatal("remote write missing", err)
	}
	f.allow(t, "read")
	denied, err = CallNode(context.Background(), f.a, "node_entry_b", write)
	if err != nil || denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatal("tightened project write rule bypassed", err, denied.Err)
	}
	nodeEntryRemote(t, f.a, read)
	// 保留机器默认read使代表关系仍存在，项目覆盖[]必须单独拒绝原操作状态。
	nodeEntryLocal(t, f.b, nodeEntryRequest("authz.delegation.set", map[string]any{"delegate_node": "node_entry_a", "principal": f.principal, "allow": []string{"read"}}))
	f.allow(t)
	deniedStatus, err := CallNode(context.Background(), f.a, "node_entry_b", nodeEntryRequest("op.status", map[string]any{"op": written.Op}))
	if err != nil || deniedStatus.Err == nil || deniedStatus.Err.Reason != "delegation_action_denied" {
		t.Fatal("status bypassed project override while principal remained represented", err, deniedStatus.Err)
	}
	f.allow(t, "read")
	sourceDB := nodeEntryDB(t, f.a)
	if _, err := sourceDB.Exec(`UPDATE authz_client SET run_profile='read_only' WHERE auth_kind='local'`); err != nil {
		t.Fatal(err)
	}
	f.allow(t, "read", "write")
	denied, err = CallNode(context.Background(), f.a, "node_entry_b", write)
	if err != nil || denied.Err == nil || denied.Err.Reason != "read_only_profile" {
		t.Fatal("source read-only client escalated via target owner", err, denied.Err)
	}
	var received int
	if err := targetDB.QueryRow(`SELECT count(*) FROM op_log WHERE id=?`, denied.Op).Scan(&received); err != nil || received != 0 {
		t.Fatal("source denied write reached target", err)
	}
	unknown, err := CallNode(context.Background(), f.a, "node_entry_b", nodeEntryRequest("remote.unknown", map[string]any{}))
	if err != nil || unknown.Err == nil || unknown.Err.Reason != "read_only_profile" {
		t.Fatal("unknown operation risk treated as read", err, unknown.Err)
	}
	nodeEntryRemote(t, f.a, read)
	forged, err := callPrivate(context.Background(), f.a, "/node/invoke", map[string]any{"target": "node_entry_b", "request": read, "principal": "prn_forged"})
	if err != nil || forged.Err == nil || forged.Err.Code != errs.InvalidInput {
		t.Fatal("private entry accepted caller principal", err, forged.Err)
	}
	f.allow(t)
	nodeEntryLocal(t, f.b, nodeEntryRequest("authz.delegation.reset", map[string]any{"delegate_node": "node_entry_a", "principal": f.principal}))
	denied, err = CallNode(context.Background(), f.a, "node_entry_b", read)
	if err != nil || denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatal("revoked project access bypassed", err, denied.Err)
	}
	f.allow(t, "read")
	nodeEntryRemote(t, f.a, read)
	nodeEntryLocal(t, f.b, nodeEntryRequest("node.revoke", map[string]any{"node": "node_entry_a"}))
	var nodeState, representatives string
	if err := targetDB.QueryRow(`SELECT state,can_act_for FROM res_node WHERE id='node_entry_a'`).Scan(&nodeState, &representatives); err != nil || nodeState != "revoked" || representatives != "[]" {
		t.Fatalf("node revocation not persisted: %s %s %v", nodeState, representatives, err)
	}
	if after, err := CallNode(context.Background(), f.a, "node_entry_b", read); err == nil && after.Err == nil {
		t.Fatal("revoked node still performed a remote read")
	}
	var ended, audits int
	if err := sourceDB.QueryRow(`SELECT count(*) FROM op_log WHERE id=? AND name='fs.write' AND target='node_entry_b' AND ended_at IS NOT NULL`, written.Op).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	if err := sourceDB.QueryRow(`SELECT count(*) FROM audit WHERE op=? AND action='fs.write'`, written.Op).Scan(&audits); err != nil || ended != 1 || audits != 1 {
		t.Fatal("source operation/audit missing", err)
	}

	for _, home := range []string{f.a, f.b} {
		entries, err := os.ReadDir(filepath.Join(home, "logs"))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(home, "logs", entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte("private_payload_not_for_logs")) {
				t.Fatal("request body entered ordinary logs")
			}
		}
	}
}

type relayWrite struct {
	path    string
	content []byte
}

type nodeEntryRelay struct {
	listener    net.Listener
	target      string
	dropAfter   atomic.Pointer[relayWrite]
	dropped     atomic.Int64
	mu          sync.Mutex
	connections map[net.Conn]struct{}
}

func newNodeEntryRelay(t *testing.T, target string) *nodeEntryRelay {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := &nodeEntryRelay{listener: listener, target: target, connections: make(map[net.Conn]struct{})}
	t.Cleanup(func() {
		_ = listener.Close()
		relay.mu.Lock()
		for conn := range relay.connections {
			_ = conn.Close()
		}
		relay.mu.Unlock()
	})
	go func() {
		for {
			source, err := listener.Accept()
			if err != nil {
				return
			}
			destination, err := net.Dial("tcp", target)
			if err != nil {
				_ = source.Close()
				continue
			}
			relay.mu.Lock()
			relay.connections[source] = struct{}{}
			relay.connections[destination] = struct{}{}
			relay.mu.Unlock()
			go func() {
				defer func() {
					_ = source.Close()
					_ = destination.Close()
					relay.mu.Lock()
					delete(relay.connections, source)
					delete(relay.connections, destination)
					relay.mu.Unlock()
				}()
				go func() { _, _ = io.Copy(destination, source); _ = destination.Close() }()
				buffer := make([]byte, 32<<10)
				for {
					count, err := destination.Read(buffer)
					if count > 0 {
						// 同一通道也有后台流量。等目标内容真正落盘，再截断返回方向。
						if want := relay.dropAfter.Load(); want != nil {
							data, readErr := os.ReadFile(want.path)
							if readErr == nil && bytes.Equal(data, want.content) && relay.dropAfter.CompareAndSwap(want, nil) {
								relay.dropped.Add(1)
								return
							}
						}
						if _, writeErr := source.Write(buffer[:count]); writeErr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return relay
}
func TestNodeChannelWriteLossThenExplicitStatus(t *testing.T) {
	address := pairingAddress(t)
	relay := newNodeEntryRelay(t, address)
	f := setupNodeEntry(t, "wss://"+relay.listener.Addr().String()+"/node", address)
	f.allow(t, "read", "write")
	read := nodeEntryRequest("fs.read", map[string]any{"path": "unimi://entry-b/project/data.txt"})
	initial := nodeEntryRemote(t, f.a, read)
	revision := initial.Data.(map[string]any)["revision"]
	const written = "one-write-before-lost-receipt"
	relay.dropAfter.Store(&relayWrite{filepath.Join(f.workspace, "data.txt"), []byte(written)})
	result, err := CallNode(context.Background(), f.a, "node_entry_b", nodeEntryRequest("fs.write", map[string]any{"path": "unimi://entry-b/project/data.txt", "content": written, "if_revision": revision}))
	if err != nil || result.Err == nil || result.Err.Code != errs.UnknownOutcome || result.Err.SideEffect != errs.SideEffectPossible {
		t.Fatal("write response loss was not unknown", err, result.Err)
	}
	if relay.dropped.Load() != 1 {
		t.Fatal("test did not lose response")
	}
	content, err := os.ReadFile(filepath.Join(f.workspace, "data.txt"))
	if err != nil || string(content) != written {
		t.Fatal("target write did not happen", err)
	}
	status := nodeEntryRemote(t, f.a, nodeEntryRequest("op.status", map[string]any{"op": result.Op}))
	entry := status.Data.(map[string]any)
	if entry["id"] != string(result.Op) || entry["ended_at"] == nil || entry["code"] != nil {
		t.Fatal("explicit original op status did not recover", entry)
	}
	db := nodeEntryDB(t, f.b)
	var writes int
	if err := db.QueryRow(`SELECT count(*) FROM op_log WHERE name='fs.write' AND via_node='node_entry_a'`).Scan(&writes); err != nil || writes != 1 {
		t.Fatal("lost write automatically resent", err, writes)
	}
	f.allow(t)
	denied, err := CallNode(context.Background(), f.a, "node_entry_b", nodeEntryRequest("op.status", map[string]any{"op": result.Op}))
	if err != nil || denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatal("status bypassed current project authorization", err, denied.Err)
	}
}

func TestNodeChannelStopsUnfinishedHandshake(t *testing.T) {
	address := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+address+"/node", address)
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}}
	defer transport.CloseIdleConnections()
	conn, _, err := websocket.Dial(context.Background(), "wss://"+address+"/node", &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	// 只完成WebSocket升级，故意不发送Hello；Serve退出也必须关闭这个连接。
	f.stopB()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("unfinished handshake survived Serve exit", err)
	}
}

func TestNodeChannelRejectsLateRegistrationAfterRevoke(t *testing.T) {
	address := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+address+"/node", address)
	f.stopA()
	ctx := context.Background()
	state, err := store.Open(ctx, filepath.Join(f.a, "state", "unimi.db"), "node_entry_a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	recorder := obs.New(state.DB(), slog.New(slog.NewJSONHandler(io.Discard, nil)))
	dispatcher := dispatch.New(state.DB(), recorder, "node_entry_a", authz.NewDelegations(state, "node_entry_a"))
	links, err := newNodeChannels(ctx, state, f.a, "node_entry_a", dispatcher, recorder, map[string]string{"node_entry_b": "wss://" + address + "/node"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := links.close(cleanup); err != nil {
			t.Error(err)
		}
	})
	// 固定顺序：TLS/签名握手完成，暂不登记，再执行真实撤销事务及即时关闭回调。
	link, err := links.hub.Dial(links.ctx, "wss://"+address+"/node", "node_entry_b")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = link.Close() })
	resources, err := resource.New(ctx, state, f.a, "node_entry_a", "minimal", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resources.BindNodeRevoker(links.revoke)
	if err := resources.RevokeNode(ctx, "node_entry_b"); err != nil {
		t.Fatal(err)
	}
	links.register(link)
	select {
	case <-link.Done():
	default:
		t.Fatal("late registration kept a revoked channel alive")
	}
	links.mu.Lock()
	active, outbound := len(links.active), len(links.outbound)
	links.mu.Unlock()
	if active != 0 || outbound != 0 {
		t.Fatal("revoked channel entered a connection table", active, outbound)
	}
	if next, err := links.connection("node_entry_b"); err == nil || next != nil {
		t.Fatal("revoked route was cached or reopened", err)
	}
}

func TestValidatePulledEventScope(t *testing.T) {
	base := event.Event{Node: "node_source", Resource: "ws_allowed", Seq: 2}
	for name, item := range map[string]event.Event{
		"source":   {Node: "node_other", Resource: base.Resource, Seq: 2},
		"resource": {Node: base.Node, Resource: "ws_other", Seq: 2},
		"before":   {Node: base.Node, Resource: base.Resource, Seq: 1},
	} {
		if err := validatePulledEvent(item, base.Node, base.Resource, 1); err == nil {
			t.Fatalf("%s event scope accepted", name)
		}
	}
	if err := validatePulledEvent(base, base.Node, base.Resource, 1); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
}

func TestSyncCadenceBlockedForStableSyncFailures(t *testing.T) {
	for name, err := range map[string]error{
		"permission":   errs.New(errs.PermissionDenied, "sync_delegation_expired", "expired"),
		"feature":      errs.New(errs.Precondition, "node_feature_unavailable", "feature"),
		"resync":       errs.New(errs.Precondition, "sync_resync_unavailable", "resync"),
		"precondition": errs.New(errs.Precondition, "sync_pull_scope_mismatch", "stable"),
	} {
		t.Run(name, func(t *testing.T) {
			if !syncCadenceBlocked(err) {
				t.Fatalf("stable sync error did not trigger cadence backoff: %v", err)
			}
		})
	}
	if syncCadenceBlocked(errs.New(errs.Unavailable, "sync_pull_failed", "temporary")) {
		t.Fatal("temporary transport failure should remain retryable")
	}
}
