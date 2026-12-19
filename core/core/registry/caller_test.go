package registry_test

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/registry"
)

func TestHostCallerUsesVerifiedContext(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{})
	plugin := newFixture("caller")
	if err := r.Load(ctx, plugin); err != nil {
		t.Fatal(err)
	}
	for _, p := range []authz.Principal{
		{ID: "prn_user", Client: "cli_user"},
		{ID: "prn_user", Client: "cli_agent", AgentThread: "thr_verified"},
		{ID: "prn_user", ViaNode: "node_peer"},
	} {
		caller, err := plugin.h.Caller(authz.WithPrincipal(ctx, p))
		want := host.CallerInfo{Principal: p.ID, Client: p.Client, AgentThread: p.AgentThread}
		if err != nil || caller != want {
			t.Fatalf("调用来源改变: %+v %v", caller, err)
		}
	}
	if _, err := plugin.h.Caller(context.Background()); err == nil {
		t.Fatal("没有认证身份仍返回Caller")
	}
	if _, err := plugin.h.Caller(authz.WithPrincipal(ctx, authz.Principal{ID: "prn_user", ViaNode: "node_peer", AgentThread: "thr_claimed"})); err == nil {
		t.Fatal("跨节点自报Agent身份被采用")
	}
}
