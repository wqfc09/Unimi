package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/core/core/work"
	execplugin "github.com/wqfc09/unimi/plugins/execution-exec"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
)

type scopeTestPolicy struct{}

func TestDelegationPolicyAndFileScopeShareAuditIdentity(t *testing.T) {
	f := newScopeFixture(t)
	principal := string(ids.NewPrincipal())
	if _, err := f.state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'test owner',1,1)`, principal); err != nil {
		t.Fatal(err)
	}
	// 这里只构造已认证节点的权限夹具，不模拟网络认证通过。
	if _, err := f.state.DB().Exec(`INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_peer','peer','peer','fixture','minimal','linux',0,'trusted',1)`); err != nil {
		t.Fatal(err)
	}
	policy := authz.NewDelegations(f.state, "node_test")
	owner := authz.WithPrincipal(context.Background(), authz.Principal{ID: principal, Access: authz.Access{Owner: true}})
	for _, rule := range []authz.DelegationSetInput{
		{DelegateNode: "node_peer", Principal: principal, Allow: []string{"read"}},
		{DelegateNode: "node_peer", Principal: principal, Workspace: "ws_b", Allow: []string{}},
	} {
		if _, err := policy.Set(owner, rule); err != nil {
			t.Fatal(err)
		}
	}
	recorder := obs.New(f.state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d := dispatch.New(f.state.DB(), recorder, "node_test", policy)
	d.BindPrepare(newScopePreparer(f.state, f.resources, f.root))
	module, err := files.New(f.root)
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.New(f.state, d, registry.Options{})
	if err := reg.Load(owner, module); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	for _, folder := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(f.root, folder, "file.txt"), []byte(folder), 0600); err != nil {
			t.Fatal(err)
		}
	}
	peer := authz.WithPrincipal(context.Background(), authz.Principal{ID: principal, Client: "cli_peer", ViaNode: "node_peer"})
	f.dispatcher = d
	allowed := f.call(t, peer, "fs.read", files.ReadInput{Path: f.logicalA + "/file.txt"}, "")
	if allowed.Err != nil {
		t.Fatal(allowed.Err)
	}
	denied := f.call(t, peer, "fs.read", files.ReadInput{Path: f.logicalB + "/file.txt"}, "")
	if denied.Err == nil || denied.Err.Code != errs.PermissionDenied || denied.Data != nil {
		t.Fatalf("project override was bypassed: %+v", denied)
	}
	var via, client, entry, who string
	if err := f.state.DB().QueryRow(`SELECT via_node,client,entry,principal FROM op_log WHERE id=?`, denied.Op).Scan(&via, &client, &entry, &who); err != nil || via != "node_peer" || client != "cli_peer" || entry != "node" || who != principal {
		t.Fatalf("source identity lost: %s %s %s %s %v", via, client, entry, who, err)
	}
	if err := f.state.DB().QueryRow(`SELECT via_node FROM audit WHERE op=? AND decision='denied'`, denied.Op).Scan(&via); err != nil || via != "node_peer" {
		t.Fatalf("audit source lost: %s %v", via, err)
	}
	if err := policy.Reset(owner, authz.DelegationTargetInput{DelegateNode: "node_peer", Principal: principal, Workspace: "ws_b"}); err != nil {
		t.Fatal(err)
	}
	if inherited := f.call(t, peer, "fs.read", files.ReadInput{Path: f.logicalB + "/file.txt"}, ""); inherited.Err != nil {
		t.Fatalf("project did not restore machine default: %v", inherited.Err)
	}
}

func (scopeTestPolicy) Check(ctx context.Context, req authz.Request) error {
	p := authz.Identity(ctx)
	if p.ViaNode == "" {
		return nil
	}
	if len(req.Resources) == 1 && req.Resources[0] == "ws_"+p.ID {
		return nil
	}
	return errs.New(errs.PermissionDenied, "test_scope_denied", "没有该工作区权限")
}

type scopeFixture struct {
	root, logicalA, logicalB string
	state                    *store.Store
	resources                *resource.Manager
	dispatcher               *dispatch.Dispatcher
	manager                  *work.Manager
	local, a, b              context.Context
}

func newScopeFixture(t *testing.T) scopeFixture {
	t.Helper()
	return newNodeScopeFixture(t, "node_test")
}

func newNodeScopeFixture(t *testing.T, node string) scopeFixture {
	t.Helper()
	ctx := context.Background()
	f := scopeFixture{root: t.TempDir(), local: authz.WithPrincipal(ctx, authz.Principal{ID: "owner", Access: authz.Access{Owner: true}})}
	f.a = authz.WithPrincipal(ctx, authz.Principal{ID: "a", ViaNode: "node_source"})
	f.b = authz.WithPrincipal(ctx, authz.Principal{ID: "b", ViaNode: "node_source"})
	var err error
	f.root, err = filepath.EvalSymlinks(f.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a/sub", "b", "loose"} {
		if err := os.MkdirAll(filepath.Join(f.root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	f.state, err = store.Open(ctx, filepath.Join(home, "state.db"), node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.state.Close() })
	recorder := obs.New(f.state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.dispatcher = dispatch.New(f.state.DB(), recorder, node, scopeTestPolicy{})
	f.manager = work.New(f.state)
	f.dispatcher.BindWork(f.manager)
	fileModule, err := files.New(f.root)
	if err != nil {
		t.Fatal(err)
	}
	execModule, err := execplugin.New(f.root, filepath.Join(home, "exec"))
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.New(f.state, f.dispatcher, registry.Options{})
	if err := reg.Load(ctx, fileModule, execModule); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(ctx) })
	f.resources, err = resource.New(ctx, f.state, home, node, "minimal", f.root, fileModule)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		w, err := f.resources.Register(ctx, resource.RegisterInput{Workspace: "ws_" + name, Label: name, Kind: "plain", Node: node, Path: name, PathName: name})
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := f.resources.Resolve(ctx, ".", w.ID)
		if err != nil {
			t.Fatal(err)
		}
		if name == "a" {
			f.logicalA = resolved.LogicalPath
		} else {
			f.logicalB = resolved.LogicalPath
		}
	}
	f.dispatcher.BindPrepare(newScopePreparer(f.state, f.resources, f.root))
	if err := f.dispatcher.Publish("core", append(f.resources.Definitions(), f.manager.Definitions()...), nil); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f scopeFixture) call(t *testing.T, ctx context.Context, name string, input any, key string) op.Result {
	t.Helper()
	raw, err := json.Marshal(input)
	if input == nil {
		raw = []byte(`{}`)
	}
	if err != nil {
		t.Fatal(err)
	}
	return f.dispatcher.Call(ctx, op.Request{Name: name, Args: raw, IdempotencyKey: key})
}

func TestScopeRejectsForgedWorkspaceAndInfersLogicalOwner(t *testing.T) {
	f := newScopeFixture(t)
	for _, input := range []resource.PathInput{{Path: filepath.Join(f.root, "b"), Workspace: "ws_a"}, {Path: f.logicalB, Workspace: "ws_a"}} {
		result := f.call(t, f.a, "path.native", input, "")
		if result.Err == nil || result.Err.Reason != "workspace_mismatch" || result.Data != nil {
			t.Fatalf("forged scope accepted: %+v", result)
		}
	}
	denied := f.call(t, f.a, "path.logical", resource.PathInput{Path: filepath.Join(f.root, "b")}, "")
	if denied.Err == nil || denied.Err.Reason != "test_scope_denied" || denied.Data != nil {
		t.Fatalf("unscoped native path escaped authorization: %+v", denied)
	}
	allowed := f.call(t, f.b, "path.native", resource.PathInput{Path: f.logicalB}, "")
	if allowed.Err != nil || allowed.Data.(resource.NativeOutput).Workspace != "ws_b" {
		t.Fatalf("logical path owner not inferred: %+v", allowed)
	}
	if err := os.Symlink(filepath.Join(f.root, "b"), filepath.Join(f.root, "loose", "alias")); err != nil {
		t.Fatal(err)
	}
	for _, peer := range []context.Context{f.a, f.b} {
		denied = f.call(t, peer, "fs.stat", files.StatInput{Path: "loose/alias"}, "")
		if denied.Err == nil || denied.Err.Reason != "outside_workspace" {
			t.Fatalf("unregistered alias acquired remote scope: %+v", denied)
		}
	}
	denied = f.call(t, f.a, "work.list", nil, "")
	if denied.Err == nil || denied.Err.Reason != "scope_operation_unavailable" {
		t.Fatalf("global list exposed: %+v", denied)
	}
	denied = f.call(t, f.a, "exec.run", execplugin.RunInput{Workspace: "ws_a", Cwd: "../b", Script: "pwd"}, "forged-cwd")
	if denied.Err == nil || denied.Err.Reason != "outside_workspace" || denied.Data != nil {
		t.Fatalf("declared exec workspace did not constrain cwd: %+v", denied)
	}
}

func TestScopeBindsSnapshotFetchToProjectBeforeHandler(t *testing.T) {
	f := newScopeFixture(t)
	if err := f.dispatcher.Register("snapshots", snapshotFetchDefinition("node_test", nil, nil)); err != nil {
		t.Fatal(err)
	}
	request := transportrole.SnapshotFetchRequest{
		Workspace: "ws_a", Snapshot: "S-0001", Revision: "rev-1",
		SourceNode: "node_test", TargetNode: "node_source",
	}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	allowed := f.dispatcher.CallFromNode(f.a, ids.NewOp(), ids.NewOp(), op.Request{Name: "snapshot.fetch", Args: raw})
	if allowed.Err == nil || allowed.Err.Reason != "cross_node_snapshot_transfer_unavailable" {
		t.Fatalf("snapshot.fetch did not reach its handler after project binding: %+v", allowed)
	}
	var target string
	if err := f.state.DB().QueryRow(`SELECT target FROM op_log WHERE id=?`, allowed.Op).Scan(&target); err != nil || target != "ws_a" {
		t.Fatalf("snapshot.fetch lost project target: target=%q err=%v", target, err)
	}

	request.Workspace = "ws_b"
	raw, err = json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	denied := f.dispatcher.CallFromNode(f.a, ids.NewOp(), ids.NewOp(), op.Request{Name: "snapshot.fetch", Args: raw})
	if denied.Err == nil || denied.Err.Reason != "test_scope_denied" || denied.Data != nil {
		t.Fatalf("snapshot.fetch crossed project scope: %+v", denied)
	}
}

func TestScopePersistsWorkOwnerAndChecksAllFollowups(t *testing.T) {
	f := newScopeFixture(t)
	localB := authz.WithPrincipal(context.Background(), authz.Principal{ID: "b"})
	started := f.call(t, localB, "exec.run", execplugin.RunInput{Workspace: "ws_a", Cwd: "sub", Script: "pwd"}, "scope-task")
	if started.Err != nil {
		t.Fatal(started.Err)
	}
	id := started.Data.(op.WorkResult).Work
	if _, err := f.manager.Wait(f.local, id); err != nil {
		t.Fatal(err)
	}
	record, err := f.manager.Get(f.local, id)
	if err != nil || record.Workspace != "ws_a" {
		t.Fatalf("persistent owner=%+v err=%v", record, err)
	}
	for _, name := range []string{"work.status", "work.wait", "work.cancel", "exec.input", "exec.attach"} {
		result := f.call(t, f.b, name, map[string]any{"work": string(id), "data": ""}, "")
		if result.Err == nil || result.Err.Reason != "test_scope_denied" || result.Data != nil {
			t.Fatalf("%s bypassed task ownership: %+v", name, result)
		}
	}
	// 同一人从远端重放本机的键，新参数 B 不能替代原任务 A 的归属。
	result := f.call(t, f.b, "exec.run", execplugin.RunInput{Workspace: "ws_b", Script: "pwd"}, "scope-task")
	if result.Err == nil || result.Data != nil {
		t.Fatalf("cached work exposed: %+v", result)
	}
	for _, name := range []string{"work.status", "work.wait", "work.cancel", "exec.input", "exec.attach"} {
		result := f.call(t, f.a, name, map[string]any{"work": string(id), "data": ""}, "")
		if result.Err == nil || result.Err.Reason != "work_owner_required" || result.Data != nil {
			t.Fatalf("%s exposed another principal's task in the same workspace: %+v", name, result)
		}
	}
	status := f.call(t, localB, "work.status", work.WorkInput{Work: string(id)}, "")
	if status.Err != nil || status.Data == nil {
		t.Fatalf("owner cannot read task: %+v", status)
	}
	attached := f.call(t, localB, "exec.attach", execplugin.AttachInput{Work: string(id)}, "")
	if attached.Err != nil || attached.Data.(execplugin.AttachOutput).Data != filepath.Join(f.root, "a", "sub")+"\n" {
		t.Fatalf("workspace-relative cwd was not used: %+v", attached)
	}
	legacy := f.call(t, localB, "exec.run", execplugin.RunInput{Cwd: "loose", Script: "pwd"}, "legacy-task")
	if legacy.Err != nil {
		t.Fatal(legacy.Err)
	}
	legacyID := legacy.Data.(op.WorkResult).Work
	if _, err := f.manager.Wait(f.local, legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().ExecContext(f.local, `UPDATE work SET workspace=NULL WHERE id=?`, legacyID); err != nil {
		t.Fatal(err)
	}
	result = f.call(t, f.b, "work.status", work.WorkInput{Work: string(legacyID)}, "")
	if result.Err == nil || result.Err.Reason != "work_scope_unavailable" || result.Data != nil {
		t.Fatalf("legacy task acquired guessed remote scope: %+v", result)
	}
	result = f.call(t, f.b, "exec.run", execplugin.RunInput{Workspace: "ws_b", Script: "pwd"}, "legacy-task")
	if result.Err == nil || result.Err.Reason != "work_scope_unavailable" || result.Data != nil {
		t.Fatalf("NULL original scope bypassed replay denial: %+v", result)
	}
}

func TestScopeLocalLegacyAndRegisteredLogicalFiles(t *testing.T) {
	f := newScopeFixture(t)
	for _, path := range []string{"loose/note.txt", f.logicalA + "/note.txt"} {
		result := f.call(t, f.local, "fs.write", files.WriteInput{Path: path, Content: "hello", IfRevision: ""}, "")
		if result.Err != nil {
			t.Fatalf("write %s: %+v", path, result)
		}
		result = f.call(t, f.local, "fs.read", files.ReadInput{Path: path}, "")
		if result.Err != nil || result.Data.(files.ReadOutput).Content != "hello" {
			t.Fatalf("read %s: %+v", path, result)
		}
	}
	result := f.call(t, f.a, "fs.read", files.ReadInput{Path: f.logicalA + "/note.txt"}, "")
	if result.Err != nil || result.Data.(files.ReadOutput).Content != "hello" {
		t.Fatalf("project read failed: %+v", result)
	}
	for _, path := range []string{"loose/note.txt", "../escape", "unimi://missing/a/note.txt"} {
		result := f.call(t, f.a, "fs.read", files.ReadInput{Path: path}, "")
		if result.Err == nil || result.Data != nil {
			t.Fatalf("unresolved scope exposed content for %s: %+v", path, result)
		}
	}
}

func TestScopePreservesFileSymlinkStatAndWriteRules(t *testing.T) {
	f := newScopeFixture(t)
	for _, directory := range []string{"a", "loose"} {
		if err := os.WriteFile(filepath.Join(f.root, directory, "target.txt"), []byte("before"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target.txt", filepath.Join(f.root, directory, "alias")); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"a/alias", filepath.Join(f.root, "a", "alias"), f.logicalA + "/alias", "loose/alias"} {
		stat := f.call(t, f.local, "fs.stat", files.StatInput{Path: path}, "")
		if stat.Err != nil {
			t.Fatalf("stat alias %s: %+v", path, stat)
		}
		info := stat.Data.(source.Info)
		if info.Mode&os.ModeSymlink == 0 || info.Link != "target.txt" {
			t.Fatalf("alias metadata replaced by target for %s: %+v", path, info)
		}
		read := f.call(t, f.local, "fs.read", files.ReadInput{Path: path}, "")
		if read.Err != nil || read.Data.(files.ReadOutput).Content != "before" {
			t.Fatalf("read alias %s: %+v", path, read)
		}
		write := f.call(t, f.local, "fs.write", files.WriteInput{Path: path, Content: "after", IfRevision: read.Data.(files.ReadOutput).Revision}, "")
		if write.Err == nil || write.Err.Reason != "symlink_write_unsupported" {
			t.Fatalf("alias write bypassed file rules for %s: %+v", path, write)
		}
	}
	for _, directory := range []string{"a", "loose"} {
		content, err := os.ReadFile(filepath.Join(f.root, directory, "target.txt"))
		if err != nil || string(content) != "before" {
			t.Fatalf("alias write changed target %s: content=%q err=%v", directory, content, err)
		}
	}
}

func TestScopeRejectsCrossWorkspaceSymlinkBeforeFileResults(t *testing.T) {
	f := newScopeFixture(t)
	if err := os.WriteFile(filepath.Join(f.root, "b", "target.txt"), []byte("B content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../b/target.txt", filepath.Join(f.root, "a", "alias")); err != nil {
		t.Fatal(err)
	}
	// b 身份只有 B 权限；A 中的链接元数据与路径不能借 B 目标的权限返回。
	for _, path := range []string{"a/alias", filepath.Join(f.root, "a", "alias"), f.logicalA + "/alias"} {
		for _, name := range []string{"fs.stat", "fs.read"} {
			result := f.call(t, f.b, name, map[string]any{"path": path}, "")
			if result.Err == nil || result.Err.Reason != "outside_workspace" || result.Data != nil {
				t.Fatalf("B permission exposed A alias through %s %s: %+v", name, path, result)
			}
		}
	}
	allowed := f.call(t, f.b, "fs.read", files.ReadInput{Path: "b/target.txt"}, "")
	if allowed.Err != nil || allowed.Data.(files.ReadOutput).Content != "B content" {
		t.Fatalf("direct B read failed: %+v", allowed)
	}
}

func TestRemoteOperationStatusUsesOriginalOwnerAndWorkspace(t *testing.T) {
	f := newScopeFixture(t)
	rec := obs.New(f.state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := f.dispatcher.Publish("observations", rec.Definitions(), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "a", "file.txt"), []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	result := f.call(t, f.a, "fs.read", files.ReadInput{Path: f.logicalA + "/file.txt"}, "")
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	input := obs.TraceInput{Op: string(result.Op)}
	if status := f.call(t, f.a, "op.status", input, ""); status.Err != nil {
		t.Fatal(status.Err)
	}
	if status := f.call(t, f.b, "op.status", input, ""); status.Err == nil || status.Err.Reason != "operation_owner_required" {
		t.Fatalf("other principal read operation: %+v", status)
	}
	// 同一主体在本机访问另一个项目后，远端查询仍受自己的项目委托范围约束。
	localA := authz.WithPrincipal(context.Background(), authz.Principal{ID: "a", Access: authz.Access{Owner: true}})
	localResult := f.call(t, localA, "fs.stat", files.StatInput{Path: f.logicalB}, "")
	if localResult.Err != nil {
		t.Fatal(localResult.Err)
	}
	if status := f.call(t, f.a, "op.status", obs.TraceInput{Op: string(localResult.Op)}, ""); status.Err == nil || status.Err.Reason != "test_scope_denied" {
		t.Fatalf("original workspace authorization bypassed: %+v", status)
	}
	if trace := f.call(t, f.a, "op.trace", input, ""); trace.Err == nil {
		t.Fatal("remote full trace unexpectedly enabled")
	}
}
