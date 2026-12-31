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
	"github.com/wqfc09/unimi/plugins/collaboration-collab"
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
	tokens := authz.NewTokens(f.state, "node_test")
	policy := apiKeyExecutionPolicy{base: authz.NewScopedPolicy(tokens, authz.LocalPolicy{}), checkAgent: agentRunCheck(f.state, "node_test")}
	d := dispatch.New(f.state.DB(), recorder, "node_test", policy)
	d.BindWork(f.manager)
	d.BindPrepare(newScopePreparer(f.state, f.resources, f.root))
	if err := d.Register("tools", d.CatalogDefinitions()[0]); err != nil {
		t.Fatal(err)
	}
	reg := registry.New(f.state, d, registry.Options{})
	if err := reg.Load(ctx, agents, collab.NewWithSessionResolver(nil)); err != nil {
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
	server := httptest.NewUnstartedServer(nil)
	address := server.Listener.Addr().String()
	server.Config.Handler, err = newMCPHandler(tokens, d, address, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	server.Start()
	t.Cleanup(server.Close)
	client := (&mcpFixture{address: address}).connect(t, key, "2026-07-28")
	catalog := requireMCPResult(t, mcpCall(t, client, "tools_search", map[string]any{}))
	var canSend bool
	for _, raw := range catalog.Data.([]any) {
		name := raw.(map[string]any)["name"].(string)
		if strings.HasPrefix(name, "agent.") {
			t.Fatalf("受管线程发现了宿主工具: %s", name)
		}
		canSend = canSend || name == "inbox.send"
	}
	if !canSend {
		t.Fatal("协作目录缺少 inbox.send")
	}
	if blocked := mcpInvoke(t, client, "agent.thread.get", map[string]any{"thread": request.Run}); blocked.Err == nil || blocked.Err.Reason != "agent_private_workspace_required" {
		t.Fatal("通用调用绕过了线程工具过滤", blocked.Err)
	}
	send := func(key string, args map[string]any) op.Result {
		return mcpCall(t, client, "op.invoke", map[string]any{"name": "inbox.send", "args": args, "idempotency_key": key})
	}
	body := map[string]any{"question": "确认本次副本？"}
	sent := requireMCPResult(t, send("valid", map[string]any{"body": body, "from_ref": "forged", "thread_ref": "forged"}))
	msg := sent.Data.(map[string]any)["message"].(map[string]any)
	if msg["to_ref"] != p.ID || msg["from_ref"] != p.ID || msg["thread_ref"] != request.Run {
		t.Fatal("决策消息没有交给创建用户")
	}
	if send("foreign", map[string]any{"body": body, "to": "prn_01JC8Z4K000000000000000000"}).Err == nil {
		t.Fatal("线程越权指定了收件人")
	}
	var delivered int
	if err := f.state.DB().QueryRowContext(ctx, "SELECT count(*) FROM p_inbox_message WHERE from_ref=? AND to_ref=? AND thread_ref=?", p.ID, p.ID, request.Run).Scan(&delivered); err != nil || delivered != 1 {
		t.Fatal("消息缺少可信线程归属", delivered, err)
	}
	if resources, err := client.ListResources(ctx, nil); err != nil || len(resources.Resources) != 0 {
		t.Fatal("线程收到宿主管理技能", err)
	}
	if err := policy.Check(authz.WithPrincipal(ctx, caller), authz.Request{Node: "node_test", Operation: "plan.get", Risk: op.RiskRead, Resources: []string{"ws_a"}}); err != nil {
		t.Fatal("授权的工作区协作被拒绝", err)
	}
	if err := policy.Check(authz.WithPrincipal(ctx, caller), authz.Request{Node: "node_test", Operation: "plan.get", Risk: op.RiskRead, Resources: []string{"ws_b"}}); err == nil {
		t.Fatal("child token escaped its workspace")
	}
	if _, err := f.state.DB().ExecContext(ctx, "UPDATE work SET state='cancel_requested' WHERE id='w_agent'"); err != nil {
		t.Fatal(err)
	}
	if err := policy.Check(authz.WithPrincipal(ctx, caller), authz.Request{Node: "node_test", Operation: "plan.get", Risk: op.RiskRead, Resources: []string{"ws_a"}}); err == nil {
		t.Fatal("任务取消后仍接受协作操作")
	}
	if _, err := f.state.DB().ExecContext(ctx, "UPDATE work SET state='running' WHERE id='w_agent'"); err != nil {
		t.Fatal(err)
	}
	wrong := request
	wrong.Identity = "agt_other"
	if _, err := issue(ctx, wrong); err == nil {
		t.Fatal("environment identity substituted")
	}
	if _, err := sessions.End(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListTools(ctx, nil); err == nil {
		t.Fatal("创建会话结束后旧连接仍能读取工具")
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
