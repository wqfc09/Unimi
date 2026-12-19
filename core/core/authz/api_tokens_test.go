package authz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
)

func tokenFixture(t *testing.T) (*delegationFixture, *Tokens, context.Context) {
	t.Helper()
	f := newDelegationFixture(t)
	if _, err := f.state.DB().Exec(`INSERT INTO authz_client(id,principal,label,auth_kind,run_profile,created_at) VALUES('cli_owner','prn_owner','fixture','local','default',1)`); err != nil {
		t.Fatal(err)
	}
	owner := WithPrincipal(context.Background(), Principal{ID: "prn_owner", Client: "cli_owner", Access: Access{Owner: true}})
	return f, NewTokens(f.state, "node_self"), owner
}
func issueFixtureToken(t *testing.T, tokens *Tokens, owner context.Context, label, workspace string, risks ...op.Risk) IssuedToken {
	t.Helper()
	issued, err := tokens.Issue(owner, TokenIssueOptions{Label: label, Scopes: []TokenScope{{Workspace: workspace, Risk: risks}}, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return issued
}
func tokenContext(t *testing.T, tokens *Tokens, key string) context.Context {
	t.Helper()
	p, err := tokens.Authenticate(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return WithPrincipal(context.Background(), p)
}
func checkToken(t *testing.T, policy *ScopedPolicy, ctx context.Context, request Request, want bool) {
	t.Helper()
	err := policy.Check(ctx, request)
	if want && err != nil {
		t.Fatalf("错误拒绝: %+v %v", request, err)
	}
	if !want && (err == nil || errs.Normalize(err).Code != errs.PermissionDenied) {
		t.Fatalf("错误放行: %+v %v", request, err)
	}
}

func TestAPITokenIsolationDiscoveryAndRevocation(t *testing.T) {
	f, tokens, owner := tokenFixture(t)
	a := issueFixtureToken(t, tokens, owner, "client-a", "ws_a", op.RiskRead, op.RiskWrite, op.RiskExec)
	b := issueFixtureToken(t, tokens, owner, "client-b", "ws_b", op.RiskRead)
	if a.Key == b.Key || len(a.Key) != 43 || a.Client.ID == b.Client.ID {
		t.Fatal("客户端没有独立256位key")
	}
	aCtx, bCtx := tokenContext(t, tokens, a.Key), tokenContext(t, tokens, b.Key)
	policy := NewScopedPolicy(tokens, f.policy)
	readA := Request{Node: "node_self", Operation: "fs.read", Risk: op.RiskRead, Resources: []string{"ws_a"}}
	readB := Request{Node: "node_self", Operation: "fs.read", Risk: op.RiskRead, Resources: []string{"ws_b"}}
	checkToken(t, policy, aCtx, readA, true)
	checkToken(t, policy, aCtx, readB, false)
	checkToken(t, policy, bCtx, readB, true)
	checkToken(t, policy, bCtx, readA, false)
	checkToken(t, policy, aCtx, Request{Node: "node_self", Operation: "pair.read", Risk: op.RiskRead, Resources: []string{"ws_a", "ws_b"}}, false)
	checkToken(t, policy, aCtx, Request{Node: "node_self", Operation: "unknown.read", Risk: op.RiskRead}, false)
	checkToken(t, policy, aCtx, Request{Node: "node_self", Operation: "tools.search", Risk: op.RiskRead}, true)
	checkToken(t, policy, aCtx, Request{Node: "node_self", Operation: "fs.write", Risk: op.RiskWrite, Discovery: true}, true)
	checkToken(t, policy, bCtx, Request{Node: "node_self", Operation: "fs.write", Risk: op.RiskWrite, Discovery: true}, false)
	checkToken(t, policy, aCtx, Request{Node: "node_self", Operation: "config.reload", Risk: op.RiskAdmin, Resources: []string{"ws_a"}}, false)
	p := Identity(aCtx)
	p.Access.ReadOnly = true
	checkToken(t, policy, WithPrincipal(aCtx, p), Request{Node: "node_self", Risk: op.RiskWrite, Resources: []string{"ws_a"}}, false)
	p = Identity(aCtx)
	p.ID = "prn_other"
	checkToken(t, policy, WithPrincipal(aCtx, p), readA, false)
	metadata, err := tokens.Metadata(bCtx, Identity(bCtx))
	if err != nil || metadata.ID != b.Client.ID {
		t.Fatalf("当前元数据: %+v %v", metadata, err)
	}
	listed, err := tokens.List(owner)
	if err != nil || len(listed) != 2 {
		t.Fatalf("客户端列表: %+v %v", listed, err)
	}
	encoded, _ := json.Marshal(listed)
	if strings.Contains(string(encoded), a.Key) || strings.Contains(string(encoded), b.Key) {
		t.Fatal("列表泄漏key")
	}
	var stored string
	if err := f.state.DB().QueryRow(`SELECT hash FROM authz_token WHERE client=?`, a.Client.ID).Scan(&stored); err != nil || stored != tokenHash(a.Key) || len(stored) != 64 {
		t.Fatalf("没有仅存SHA256: %q %v", stored, err)
	}
	if err := tokens.Revoke(aCtx, b.Client.ID); err == nil {
		t.Fatal("API key能管理其他客户端")
	}
	if err := tokens.Revoke(owner, a.Client.ID); err != nil {
		t.Fatal(err)
	}
	checkToken(t, policy, aCtx, readA, false)
	checkToken(t, policy, bCtx, readB, true)
	if _, err := tokens.Authenticate(context.Background(), a.Key); err == nil {
		t.Fatal("撤销key仍可认证")
	}
	if _, err := tokens.Metadata(aCtx, Identity(aCtx)); err == nil {
		t.Fatal("长上下文仍可读撤销key元数据")
	}
	if _, err := f.state.DB().Exec(`UPDATE authz_client SET revoked_at=1 WHERE id=?`, b.Client.ID); err != nil {
		t.Fatal(err)
	}
	checkToken(t, policy, bCtx, readB, false)
}

func TestAPITokenProfilesExpiryIssuanceAndSessionIntersection(t *testing.T) {
	f, tokens, owner := tokenFixture(t)
	a := issueFixtureToken(t, tokens, owner, "client-a", "ws_a", op.RiskRead, op.RiskWrite)
	ctx := tokenContext(t, tokens, a.Key)
	policy := NewScopedPolicy(tokens, LocalPolicy{})
	write := Request{Node: "node_self", Risk: op.RiskWrite, Resources: []string{"ws_a"}}
	checkToken(t, policy, ctx, write, true)
	if _, err := f.state.DB().Exec(`UPDATE authz_client SET run_profile='read_only' WHERE id=?`, a.Client.ID); err != nil {
		t.Fatal(err)
	}
	checkToken(t, policy, ctx, write, false)
	scopes, err := tokens.SessionScopes(ctx, "ws_a")
	if err != nil || len(scopes) != 1 || len(scopes[0].Risk) != 1 || scopes[0].Risk[0] != op.RiskRead {
		t.Fatalf("session范围扩大: %+v %v", scopes, err)
	}
	if _, err := tokens.SessionScopes(ctx, ""); err == nil {
		t.Fatal("项目scope变成全局session")
	}
	if _, err := tokens.Issue(ctx, TokenIssueOptions{Label: "self-issued", Scopes: []TokenScope{{Node: "*", Risk: []op.Risk{op.RiskRead}}}, ExpiresAt: time.Now().Add(time.Hour)}); err == nil {
		t.Fatal("API key自行签发")
	}
	if _, err := f.state.DB().Exec(`UPDATE authz_token SET expires_at=? WHERE client=?`, time.Now().Add(-time.Second).UnixMilli(), a.Client.ID); err != nil {
		t.Fatal(err)
	}
	checkToken(t, policy, ctx, Request{Node: "node_self", Operation: "tools.search", Risk: op.RiskRead}, false)
	if _, err := tokens.Authenticate(context.Background(), a.Key); err == nil {
		t.Fatal("过期key仍可认证")
	}
	for _, input := range []TokenIssueOptions{
		{Label: "missing-expiry", Scopes: []TokenScope{{Workspace: "ws_a", Risk: []op.Risk{op.RiskRead}}}},
		{Label: "invalid-scope", ExpiresAt: time.Now().Add(time.Hour), Scopes: []TokenScope{{Workspace: "ws_a", Node: "*", Risk: []op.Risk{op.RiskRead}}}},
		{Label: "invalid-risk", ExpiresAt: time.Now().Add(time.Hour), Scopes: []TokenScope{{Node: "*", Risk: []op.Risk{op.RiskAdmin}}}},
		{Label: "remote-node", ExpiresAt: time.Now().Add(time.Hour), Scopes: []TokenScope{{Node: "node_peer", Risk: []op.Risk{op.RiskRead}}}},
		{Label: "remote-workspace", ExpiresAt: time.Now().Add(time.Hour), Scopes: []TokenScope{{Workspace: "ws_remote", Risk: []op.Risk{op.RiskRead}}}},
		{Label: "reader-write", Principal: "prn_reader", ExpiresAt: time.Now().Add(time.Hour), Scopes: []TokenScope{{Workspace: "ws_a", Risk: []op.Risk{op.RiskWrite}}}},
	} {
		if _, err := tokens.Issue(owner, input); err == nil {
			t.Fatalf("非法签发被接受: %s", input.Label)
		}
	}
	readonlyOwner := Identity(owner)
	readonlyOwner.Access.ReadOnly = true
	if _, err := tokens.Issue(WithPrincipal(owner, readonlyOwner), TokenIssueOptions{Label: "source-readonly", ExpiresAt: time.Now().Add(time.Hour), Scopes: []TokenScope{{Node: "*", Risk: []op.Risk{op.RiskRead}}}}); err == nil {
		t.Fatal("源只读身份签发了key")
	}
	nodeKey, err := tokens.Issue(owner, TokenIssueOptions{Label: "node-reader", RunProfile: "read_only", ExpiresAt: time.Now().Add(time.Hour), Scopes: []TokenScope{{Node: "*", Risk: []op.Risk{op.RiskRead}}}})
	if err != nil {
		t.Fatal(err)
	}
	nodeCtx := tokenContext(t, tokens, nodeKey.Key)
	checkToken(t, policy, nodeCtx, Request{Node: "node_self", Operation: "node.list", Risk: op.RiskRead}, true)
	checkToken(t, policy, nodeCtx, Request{Node: "node_peer", Operation: "node.list", Risk: op.RiskRead}, false)
	if _, err := tokens.SessionScopes(nodeCtx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET state='archived' WHERE id='ws_a'`); err != nil {
		t.Fatal(err)
	}
	checkToken(t, policy, nodeCtx, Request{Node: "node_self", Risk: op.RiskRead, Resources: []string{"ws_a"}}, false)
}
