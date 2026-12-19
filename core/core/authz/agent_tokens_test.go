package authz

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

func TestOrdinaryTokenCannotClaimAgentThread(t *testing.T) {
	f, tokens, owner := tokenFixture(t)
	thread := string(ids.NewThread())
	issued := issueFixtureToken(t, tokens, owner, "agent@"+thread, "ws_a", op.RiskRead)
	ctx := tokenContext(t, tokens, issued.Key)
	if Identity(ctx).AgentThread != "" || issued.Client.AgentThread != "" {
		t.Fatal("显示名称变成了Agent身份")
	}
	p := Identity(ctx)
	p.AgentThread = thread
	checkToken(t, NewScopedPolicy(tokens, f.policy), WithPrincipal(ctx, p), Request{Node: "node_self", Risk: op.RiskRead, Resources: []string{"ws_a"}}, false)
}

func TestAgentTokenRequiresTrustedRunBinding(t *testing.T) {
	_, tokens, owner := tokenFixture(t)
	in := AgentTokenOptions{Thread: string(ids.NewThread()), Workspace: "ws_a", ExpiresAt: time.Now().Add(time.Hour)}
	if _, err := NewAgentTokenIssuer(tokens, nil).Issue(owner, in); err == nil {
		t.Fatal("缺Run核验器仍能签发")
	}
	denied := errors.New("run尚未登记")
	if _, err := NewAgentTokenIssuer(tokens, func(context.Context, AgentRunAuthorization) error { return denied }).Issue(owner, in); !errors.Is(err, denied) {
		t.Fatalf("忽略Run核验失败: %v", err)
	}
	checked := false
	issuer := NewAgentTokenIssuer(tokens, func(ctx context.Context, a AgentRunAuthorization) error {
		checked = true
		if a.Thread != in.Thread || a.Workspace != in.Workspace || a.Principal != Identity(owner).ID || a.Client != Identity(owner).Client || Identity(ctx).ID != a.Principal {
			t.Fatalf("Run核验没有接收真实归属: %+v", a)
		}
		return nil
	})
	issued, err := issuer.Issue(owner, in)
	if err != nil {
		t.Fatal(err)
	}
	p, err := tokens.Authenticate(context.Background(), issued.Key)
	if err != nil || !checked || p.AgentThread != in.Thread || p.ID != Identity(owner).ID || p.Client != issued.Client.ID {
		t.Fatalf("专用凭据没有绑定来源: %+v %v", p, err)
	}
	metadata, err := tokens.Metadata(WithPrincipal(context.Background(), p), p)
	if err != nil || metadata.AgentThread != in.Thread {
		t.Fatalf("元数据丢失绑定: %+v %v", metadata, err)
	}
}

func TestAgentTokenRetainsScopeExpiryAndRevocation(t *testing.T) {
	f, tokens, owner := tokenFixture(t)
	parent, err := tokens.Issue(owner, TokenIssueOptions{Label: "parent", Scopes: []TokenScope{{Workspace: "ws_a", Risk: []op.Risk{op.RiskRead}}}, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	parentCtx := tokenContext(t, tokens, parent.Key)
	issuer := NewAgentTokenIssuer(tokens, func(context.Context, AgentRunAuthorization) error { return nil })
	in := AgentTokenOptions{Thread: string(ids.NewThread()), Workspace: "ws_b", ExpiresAt: time.Now().Add(time.Hour)}
	if _, err := issuer.Issue(parentCtx, in); err == nil {
		t.Fatal("Agent发行扩大工作区")
	}
	in.Workspace = "ws_a"
	issued, err := issuer.Issue(parentCtx, in)
	if err != nil {
		t.Fatal(err)
	}
	if issued.Client.ExpiresAt != parent.Client.ExpiresAt {
		t.Fatal("Agent发行延长原凭据期限")
	}
	ctx := tokenContext(t, tokens, issued.Key)
	policy := NewScopedPolicy(tokens, f.policy)
	read := Request{Node: "node_self", Risk: op.RiskRead, Resources: []string{"ws_a"}}
	checkToken(t, policy, ctx, read, true)
	checkToken(t, policy, ctx, Request{Node: "node_self", Risk: op.RiskWrite, Resources: []string{"ws_a"}}, false)
	checkToken(t, policy, ctx, Request{Node: "node_self", Risk: op.RiskRead, Resources: []string{"ws_b"}}, false)
	if _, err := f.state.DB().Exec(`UPDATE authz_token SET expires_at=1 WHERE client=?`, issued.Client.ID); err != nil {
		t.Fatal(err)
	}
	checkToken(t, policy, ctx, read, false)
	if _, err := tokens.Authenticate(context.Background(), issued.Key); err == nil {
		t.Fatal("过期Agent凭据仍可认证")
	}
	if _, err := f.state.DB().Exec(`UPDATE authz_token SET expires_at=? WHERE client=?`, parent.Client.ExpiresAt, issued.Client.ID); err != nil {
		t.Fatal(err)
	}
	if err := tokens.Revoke(owner, issued.Client.ID); err != nil {
		t.Fatal(err)
	}
	checkToken(t, policy, ctx, read, false)
	if _, err := tokens.Authenticate(context.Background(), issued.Key); err == nil {
		t.Fatal("撤销Agent凭据仍可认证")
	}
	if err := tokens.Revoke(owner, parent.Client.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.Issue(parentCtx, in); err == nil {
		t.Fatal("撤销的原凭据仍可发行Agent凭据")
	}
}
