package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/plugins/agent"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
)

func TestAgentMCPIssuanceUsesPersistedCreatorAndSameTransaction(t *testing.T) {
	f := newScopeFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, err := NewLocalAuthenticator(ctx, f.state, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	p, err := a.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx = authz.WithPrincipal(ctx, p)
	sessions := authz.NewSessions(f.state, "node_test")
	session, err := sessions.Start(ctx, authz.SessionStartInput{Workspace: "ws_a"})
	if err != nil {
		t.Fatal(err)
	}
	agents := agent.New(agent.Config{})
	recorder := obs.New(f.state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d := dispatch.New(f.state.DB(), recorder, "node_test", authz.LocalPolicy{})
	reg := registry.New(f.state, d, registry.Options{})
	if err := reg.Load(ctx, agents); err != nil {
		t.Fatal(err)
	}
	defer reg.Close(context.Background())
	for _, statement := range []string{
		`INSERT INTO p_agent_runtime_instance(id,driver,node,label,enabled) VALUES('rti_test','pi','node_test','fixture',1)`,
		`INSERT INTO p_agent_identity(id,label,instance,workspace,mode,created_at) VALUES('agt_test','fixture','rti_test','ws_a','fixture',1)`,
	} {
		if _, err := f.state.DB().ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.state.DB().ExecContext(ctx, `INSERT INTO op_log(id,name,node,entry,principal,client,started_at) VALUES('op_agent','agent.thread.start','node_test','cli',?,?,1)`, p.ID, p.Client); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().ExecContext(ctx, `INSERT INTO work(id,op,name,plugin,principal,workspace,state,config_version,created_at,updated_at) VALUES('w_agent','op_agent','agent.thread.start','agent',?,'ws_a','running',1,1,1)`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().ExecContext(ctx, `INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,work,started_at,creator_ref) VALUES('thr_01JC8Z4K000000000000000000','agt_test','rti_test','node_test','ws_a','starting','w_agent',1,?)`, session.ID); err != nil {
		t.Fatal(err)
	}
	// 发行checker必须复用事务，不能另借连接或跳出原快照读取创建者。
	f.state.DB().SetMaxOpenConns(1)
	tokens := authz.NewTokens(f.state, "node_test")
	issue, revoke := agentMCPCallbacks(f.state, tokens, agents, sessions, "node_test", func() string { return "http://127.0.0.1:9444/mcp" })
	request := agentenv.MCPRequest{Run: "thr_01JC8Z4K000000000000000000", Identity: "agt_test", Node: "node_test", Workspaces: []string{"ws_a"}}
	grant, err := issue(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimPrefix(grant.AuthorizationHeader, "Bearer ")
	caller, err := tokens.Authenticate(ctx, key)
	if err != nil || caller.AgentThread != "thr_01JC8Z4K000000000000000000" || caller.ID != p.ID {
		t.Fatal("thread identity lost", err)
	}
	policy := authz.NewScopedPolicy(tokens, authz.LocalPolicy{})
	if err := policy.Check(authz.WithPrincipal(ctx, caller), authz.Request{Node: "node_test", Operation: "fs.read", Risk: op.RiskRead, Resources: []string{"ws_b"}}); err == nil {
		t.Fatal("child token escaped its workspace")
	}
	wrong := request
	wrong.Identity = "agt_other"
	if _, err := issue(ctx, wrong); err == nil {
		t.Fatal("environment identity substituted")
	}
	if _, err := sessions.End(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := issue(ctx, request); err == nil {
		t.Fatal("ended creator session issued a new child credential")
	}
	if err := revoke(ctx, request.Run); err != nil {
		t.Fatal(err)
	}
	if _, err := tokens.Authenticate(ctx, key); err == nil {
		t.Fatal("complete revocation left child credential active")
	}
	if err := revoke(ctx, request.Run); err != nil {
		t.Fatal("repeat revoke failed", err)
	}
}
