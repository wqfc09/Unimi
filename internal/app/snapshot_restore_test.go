package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

type snapshotRestoreSecrets map[string][]byte

func (s snapshotRestoreSecrets) Get(_ context.Context, ref string) ([]byte, error) {
	return append([]byte(nil), s[ref]...), nil
}

func TestSnapshotRestoreRealResticAndWorkspaceScope(t *testing.T) {
	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if binary == "" {
		t.Skip("设置 UNIMI_RESTIC_BINARY 以验证真实快照恢复")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f := newScopeFixture(t)
	workspace, err := f.resources.Workspace(ctx, "ws_a")
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("temporary real-restic restore fixture\n")
	if err := os.WriteFile(filepath.Join(workspace.SourcePath, "payload.txt"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	ref := "secret://test/snapshot-restore"
	store, err := restic.New(restic.Config{Binary: binary, Location: "restore-test", Access: "direct", Repositories: map[string]restic.Repository{
		workspace.ID: {Path: filepath.Join(t.TempDir(), "repository"), PasswordRef: ref},
	}}, snapshotRestoreSecrets{ref: []byte("temporary-fake-restic-secret")})
	if err != nil {
		t.Fatal(err)
	}
	snapshots, err := resource.NewSnapshots(f.resources, []host.RoleRef{{Provider: "restic-test", Impl: store}})
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshots.ConfigurePlacement(ctx, workspace.ID, "restic-test", 0); err != nil {
		t.Fatal(err)
	}
	principal, client := string(ids.NewPrincipal()), string(ids.NewClient())
	if _, err := f.state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'restore scope fixture',1,1)`, principal); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO authz_client(id,principal,label,auth_kind,created_at) VALUES(?,?,'restore scope fixture','local',1)`, client, principal); err != nil {
		t.Fatal(err)
	}
	tokens := authz.NewTokens(f.state, "node_test")
	owner := authz.WithPrincipal(ctx, authz.Principal{ID: principal, Client: client, Access: authz.Access{Owner: true}})
	issue := func(risk op.Risk) context.Context {
		t.Helper()
		issued, err := tokens.Issue(owner, authz.TokenIssueOptions{Label: "restore scope fixture", Scopes: []authz.TokenScope{{Workspace: workspace.ID, Risk: []op.Risk{risk}}}, ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		identity, err := tokens.Authenticate(ctx, issued.Key)
		if err != nil {
			t.Fatal(err)
		}
		return authz.WithPrincipal(ctx, identity)
	}
	definitions := snapshots.Definitions()
	var restoreDef op.Def
	for _, definition := range definitions {
		if definition.Name == "snapshot.restore" {
			restoreDef = definition
			break
		}
	}
	if restoreDef.Name == "" || restoreDef.Risk != op.RiskWrite || restoreDef.Idempotency != op.IdemKeyed || restoreDef.Mode != op.ModeWork || restoreDef.Visibility != op.VisSearch {
		t.Fatalf("snapshot.restore 操作定义不符合规格：%+v", restoreDef)
	}
	prepare := newScopePreparer(f.state, f.resources, f.root)
	input := resource.SnapshotRestoreInput{Workspace: workspace.ID, Snapshot: "S-0001", Dst: filepath.Join(workspace.SourcePath, "scope-probe")}
	writeIdentity := issue(op.RiskWrite)
	writeToken, err := prepare(writeIdentity, restoreDef, input)
	if err != nil || len(writeToken.Resources) != 1 || writeToken.Resources[0] != workspace.ID || writeToken.Args.(resource.SnapshotRestoreInput).Dst != input.Dst {
		t.Fatalf("API key 未绑定原 workspace：%+v %v", writeToken, err)
	}
	policy := authz.NewScopedPolicy(tokens, authz.LocalPolicy{})
	request := authz.Request{Node: "node_test", Operation: restoreDef.Name, Risk: restoreDef.Risk, Resources: writeToken.Resources}
	if err := policy.Check(writeIdentity, request); err != nil {
		t.Fatalf("同 workspace 写权限被拒绝：%v", err)
	}
	if err := policy.Check(issue(op.RiskRead), request); err == nil {
		t.Fatal("只有读取范围的 API key 获得恢复权限")
	}
	input.Dst = filepath.Join(f.root, "b", "scope-probe")
	if _, err := prepare(writeIdentity, restoreDef, input); err == nil {
		t.Fatal("API key 用绝对路径越过 workspace")
	}
	dispatcher := dispatch.New(f.state.DB(), obs.New(f.state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil))), "node_test", scopeTestPolicy{})
	dispatcher.BindWork(f.manager)
	dispatcher.BindPrepare(prepare)
	if err := dispatcher.Publish("snapshots", definitions, nil); err != nil {
		t.Fatal(err)
	}
	call := func(name string, args any, key string) op.Result {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return dispatcher.Call(f.a, op.Request{Name: name, Args: raw, IdempotencyKey: key})
	}
	wait := func(started op.Result) op.Result {
		t.Helper()
		if started.Err != nil {
			t.Fatal(started.Err)
		}
		result, err := f.manager.Wait(ctx, started.Data.(op.WorkResult).Work)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	created := wait(call("snapshot.create", resource.SnapshotCreateInput{Workspace: workspace.ID}, "create"))
	if created.Err != nil {
		t.Fatalf("snapshot create: %+v", created.Err)
	}
	id := created.Data.(map[string]any)["snapshot"].(string)

	destination := filepath.Join(workspace.SourcePath, "restored")
	if err := os.Mkdir(destination, 0700); err != nil {
		t.Fatal(err)
	}
	restored := wait(call("snapshot.restore", resource.SnapshotRestoreInput{Workspace: workspace.ID, Snapshot: id, Dst: destination}, "restore"))
	if restored.Err != nil {
		t.Fatalf("snapshot restore: %+v", restored.Err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "payload.txt"))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("恢复内容错误：%q %v", got, err)
	}

	occupied := filepath.Join(workspace.SourcePath, "occupied")
	if err := os.Mkdir(occupied, 0700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(occupied, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep user data\n"), 0600); err != nil {
		t.Fatal(err)
	}
	refused := wait(call("snapshot.restore", resource.SnapshotRestoreInput{Workspace: workspace.ID, Snapshot: id, Dst: occupied}, "occupied"))
	if refused.Err == nil || refused.Err.Reason != "dst_not_empty" {
		t.Fatalf("非空目标未拒绝：%+v", refused)
	}
	unchanged, err := os.ReadFile(keep)
	if err != nil || string(unchanged) != "keep user data\n" {
		t.Fatalf("非空目标内容变化：%q %v", unchanged, err)
	}

	otherWorkspace, err := f.resources.Workspace(ctx, "ws_b")
	if err != nil {
		t.Fatal(err)
	}
	cross := call("snapshot.restore", resource.SnapshotRestoreInput{Workspace: workspace.ID, Snapshot: id, Dst: filepath.Join(otherWorkspace.SourcePath, "escaped")}, "cross-workspace")
	if cross.Err == nil || cross.Data != nil || cross.Err.Reason != "workspace_mismatch" {
		t.Fatalf("跨工作区恢复目标未在授权边界拒绝：%+v", cross)
	}
}
