package app

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/work"
	collab "github.com/wqfc09/unimi/plugins/collaboration-collab"
	computeruse "github.com/wqfc09/unimi/plugins/computer-use"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
)

func TestAPITokenScopePreparerBindsFilesWorkAndOperationOwner(t *testing.T) {
	f := newScopeFixture(t)
	if _, err := f.state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES('prn_token','fixture',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO authz_client(id,principal,label,auth_kind,created_at) VALUES('cli_token_issuer','prn_token','fixture','local',1)`); err != nil {
		t.Fatal(err)
	}
	owner := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_token", Client: "cli_token_issuer", Access: authz.Access{Owner: true}})
	tokens := authz.NewTokens(f.state, "node_test")
	issue := func(scope authz.TokenScope) context.Context {
		key, err := tokens.Issue(owner, authz.TokenIssueOptions{Label: "scope fixture", Scopes: []authz.TokenScope{scope}, ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		p, err := tokens.Authenticate(context.Background(), key.Key)
		if err != nil {
			t.Fatal(err)
		}
		return authz.WithPrincipal(context.Background(), p)
	}
	a := issue(authz.TokenScope{Workspace: "ws_a", Risk: []op.Risk{op.RiskRead}})
	b := issue(authz.TokenScope{Node: "*", Risk: []op.Risk{op.RiskRead}})
	prepare := newScopePreparer(f.state, f.resources, f.root)
	policy := authz.NewScopedPolicy(tokens, authz.LocalPolicy{})
	check := func(ctx context.Context, name string, args any, want bool) {
		t.Helper()
		prepared, err := prepare(ctx, op.Def{Name: name, Risk: op.RiskRead}, args)
		if err == nil {
			err = policy.Check(ctx, authz.Request{Node: "node_test", Operation: name, Risk: op.RiskRead, Resources: prepared.Resources})
		}
		if want && err != nil {
			t.Fatalf("错误拒绝%s: %v", name, err)
		}
		if !want && err == nil {
			t.Fatalf("错误放行%s", name)
		}
	}
	check(a, "fs.read", files.ReadInput{Path: f.logicalA + "/file.txt"}, true)
	check(a, "fs.read", files.ReadInput{Path: f.logicalB + "/file.txt"}, false)
	check(b, "fs.read", files.ReadInput{Path: "loose/file.txt"}, false)
	check(a, "tools.search", struct{}{}, true)
	check(a, "inbox.list", collab.ListInput{}, false)
	check(b, "inbox.list", collab.ListInput{}, true)
	check(a, "desktop.inspect", computeruse.InspectInput{AppID: "test.app"}, false)
	check(b, "desktop.inspect", computeruse.InspectInput{AppID: "test.app"}, true)
	check(a, "node.list", struct{}{}, false)
	check(b, "node.list", struct{}{}, true)
	check(b, "fixture.unknown.read", struct{}{}, false)
	// 节点主人的节点范围令牌（如浏览器会话）可读节点级摘要；只有项目范围的令牌不行。
	check(b, "hub.overview", struct{}{}, true)
	check(a, "hub.overview", struct{}{}, false)
	operation := ids.NewOp()
	p := authz.Identity(a)
	if _, err := f.state.DB().Exec(`INSERT INTO op_log(id,name,node,entry,principal,client,target,started_at) VALUES(?,'fixture','node_test','mcp',?,?,'ws_a',1)`, operation, p.ID, p.Client); err != nil {
		t.Fatal(err)
	}
	id := ids.NewWork()
	if _, err := f.state.DB().Exec(`INSERT INTO work(id,op,name,plugin,config_version,principal,workspace,state,created_at,updated_at) VALUES(?,?,'fixture','fixture',1,?,'ws_a','running',1,1)`, id, operation, p.ID); err != nil {
		t.Fatal(err)
	}
	check(a, "work.status", work.WorkInput{Work: string(id)}, true)
	check(b, "work.status", work.WorkInput{Work: string(id)}, true)
	check(a, "op.status", obs.TraceInput{Op: string(operation)}, true)
	check(b, "op.status", obs.TraceInput{Op: string(operation)}, true)
	otherProject := issue(authz.TokenScope{Workspace: "ws_b", Risk: []op.Risk{op.RiskRead}})
	check(otherProject, "work.status", work.WorkInput{Work: string(id)}, false)
	check(otherProject, "op.status", obs.TraceInput{Op: string(operation)}, false)
	check(a, "op.trace", obs.TraceInput{Op: string(operation)}, false)
	// 第二主体仅获 B 的读取权。通过真实调度检查 A 的资源、任务、回执及主机管理。
	reader := string(ids.NewPrincipal())
	if _, err := f.state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'reader',0,1)`, reader); err != nil {
		t.Fatal(err)
	}
	key, err := tokens.Issue(owner, authz.TokenIssueOptions{Label: "reader", Principal: reader, Scopes: []authz.TokenScope{{Workspace: "ws_b", Risk: []op.Risk{op.RiskRead}}}, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	other, err := tokens.Authenticate(context.Background(), key.Key)
	if err != nil {
		t.Fatal(err)
	}
	caller := authz.WithPrincipal(context.Background(), other)
	recorder := obs.New(f.state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.dispatcher = dispatch.New(f.state.DB(), recorder, "node_test", authz.NewScopedPolicy(tokens, authz.NewDelegations(f.state, "node_test")))
	f.dispatcher.BindPrepare(prepare)
	defs := append(f.resources.Definitions(), f.manager.Definitions()...)
	if err := f.dispatcher.Publish("core", append(defs, recorder.Definitions()...), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t, caller, "workspace.status", map[string]string{"workspace": "ws_b"}, ""); got.Err != nil || got.Data == nil {
		t.Fatalf("granted workspace rejected: %+v", got)
	}
	for name, args := range map[string]map[string]string{
		"workspace.status": {"workspace": "ws_a"},
		"candidate.list":   {"workspace": "ws_a"},
		"work.status":      {"work": string(id)},
		"op.status":        {"op": string(operation)},
		"node.revoke":      {"node": "node_test"},
	} {
		if got := f.call(t, caller, name, args, ""); got.Err == nil || got.Err.Code != errs.PermissionDenied || got.Data != nil {
			t.Fatalf("second principal %s: %+v", name, got)
		}
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET state='archived' WHERE id='ws_a'`); err != nil {
		t.Fatal(err)
	}
	check(a, "op.status", obs.TraceInput{Op: string(operation)}, false)
}
