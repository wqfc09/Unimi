package agent

import (
	"context"
	"database/sql"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	"github.com/wqfc09/unimi/core/contract/roles/sandbox"
	runtimefake "github.com/wqfc09/unimi/plugins/testing-runtime-fake"
)

func TestCreatorBindingAndIdentityParent(t *testing.T) {
	ctx := context.Background()
	fake, err := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal"}}})
	if err != nil {
		t.Fatal(err)
	}
	db, h, m, parentThread := fixture(t, fake)
	h.runtime = nativeModeRuntime{Runtime: fake}
	h.backend = readyBackend{}
	agentCaller := host.CallerInfo{Principal: "prn_fixture", Client: "cli_agent", AgentThread: parentThread}
	h.caller = &agentCaller

	var registerRisk op.Risk
	for _, def := range m.Definitions() {
		if def.Name == "agent.identity.register" {
			registerRisk = def.Risk
		}
	}
	if registerRisk != op.RiskAdmin {
		t.Fatalf("Agent身份登记风险被提升: %s", registerRisk)
	}

	result, err := m.identityRegister(ctx, IdentityInput{Label: "子身份", Instance: "rti_fixture", Workspace: "ws_fixture", Mode: "supervised"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	childIdentity := result.(IdentityOutput).Identity
	if kind, _, err := ids.Parse(childIdentity); err != nil || kind != ids.KindAgent {
		t.Fatalf("登记返回不符合公开契约的Agent编号: %s %v", childIdentity, err)
	}
	var parent sql.NullString
	if err := db.QueryRow(`SELECT parent FROM p_agent_identity WHERE id=?`, childIdentity).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if !parent.Valid || parent.String != "agt_fixture" {
		t.Fatalf("可信父线程身份未写入: %+v", parent)
	}
	_, err = m.threadStart(ctx, ThreadStartInput{Identity: childIdentity, Task: "父Agent创建的子任务", Snapshot: "snap_fixture"}, nil)
	if reason(err) != "agent_launch_unavailable" {
		t.Fatalf("可信父Agent启动未到达真实启动缺口: %v", err)
	}

	binding, err := m.resolveCreator(ctx, agentCaller, "", parent.String, "ws_fixture")
	if err != nil || binding.ref != parentThread {
		t.Fatalf("Agent启动创建者=%+v, err=%v", binding, err)
	}
	childThread := newID("thr_")
	if _, err := db.Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,started_at) VALUES(?,?,'rti_fixture','node_fixture','ws_fixture','starting',?)`, childThread, childIdentity, now()); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Tx(ctx, func(tx host.Tx) error { return saveCreator(ctx, tx, childThread, binding.ref) }); err != nil {
		t.Fatal(err)
	}
	var creator string
	if err := db.QueryRow(`SELECT creator_ref FROM p_agent_thread WHERE id=?`, childThread).Scan(&creator); err != nil || creator != parentThread {
		t.Fatalf("具体父线程路由=%q, err=%v", creator, err)
	}
	run, err := m.RunBinding(ctx, childThread)
	if err != nil || run.ID != childThread || run.Identity != childIdentity || run.Work != "" || run.Workspace != "ws_fixture" || run.State != "starting" || run.CreatorRef != parentThread {
		t.Fatalf("RunBinding=%+v, err=%v", run, err)
	}

	userCaller := host.CallerInfo{Principal: "prn_fixture", Client: "cli_fixture"}
	h.caller = &userCaller
	userResult, err := m.identityRegister(ctx, IdentityInput{Label: "用户身份", Instance: "rti_fixture", Workspace: "ws_fixture", Mode: "supervised"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	userIdentity := userResult.(IdentityOutput).Identity
	if err := db.QueryRow(`SELECT parent FROM p_agent_identity WHERE id=?`, userIdentity).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if parent.Valid {
		t.Fatalf("普通用户身份意外获得默认父Agent: %q", parent.String)
	}

	session := string(ids.NewSession())
	m.config.SessionResolver = func(_ context.Context, id string) (SessionBinding, error) {
		return SessionBinding{ID: id, Principal: "prn_fixture", Client: "cli_fixture", Workspace: "ws_fixture"}, nil
	}
	_, err = m.threadStart(ctx, ThreadStartInput{Identity: userIdentity, Task: "测试任务", Snapshot: "snap_fixture", Session: session}, nil)
	if reason(err) != "agent_launch_unavailable" {
		t.Fatalf("有效用户Session未到达真实启动缺口: %v", err)
	}
	m.config.SessionResolver = nil
	_, err = m.threadStart(ctx, ThreadStartInput{Identity: userIdentity, Task: "测试任务", Snapshot: "snap_fixture", Session: session}, nil)
	if reason(err) != "creator_session_unavailable" {
		t.Fatalf("缺少SessionResolver未明确失败: %v", err)
	}
}

func TestCreatorRejectsInvalidSessionAndParent(t *testing.T) {
	ctx := context.Background()
	fake, err := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal"}}})
	if err != nil {
		t.Fatal(err)
	}
	db, h, m, parentThread := fixture(t, fake)
	caller := host.CallerInfo{Principal: "prn_fixture", Client: "cli_fixture"}
	h.caller = &caller
	session := string(ids.NewSession())
	m.config.SessionResolver = func(_ context.Context, id string) (SessionBinding, error) {
		return SessionBinding{ID: id, Principal: "prn_other", Client: "cli_other", Workspace: "ws_fixture"}, nil
	}
	if _, err := m.resolveCreator(ctx, caller, session, "", "ws_fixture"); reason(err) != "creator_session_mismatch" {
		t.Fatalf("其他用户Session被接受: %v", err)
	}
	m.config.SessionResolver = func(_ context.Context, id string) (SessionBinding, error) {
		ended := int64(1)
		return SessionBinding{ID: id, Principal: "prn_fixture", Client: "cli_fixture", Workspace: "ws_fixture", EndedAt: &ended}, nil
	}
	if _, err := m.resolveCreator(ctx, caller, session, "", "ws_fixture"); reason(err) != "creator_session_ended" {
		t.Fatalf("已结束Session被接受: %v", err)
	}

	agentCaller := host.CallerInfo{Principal: "prn_fixture", Client: "cli_agent", AgentThread: parentThread}
	if _, err := m.resolveCreator(ctx, agentCaller, session, "", "ws_fixture"); reason(err) != "agent_session_override" {
		t.Fatalf("Agent可覆盖创建者来源: %v", err)
	}
	if _, err := m.resolveCreator(ctx, agentCaller, "", "agt_other", "ws_fixture"); reason(err) != "identity_parent_mismatch" {
		t.Fatalf("其他父Agent可启动此身份: %v", err)
	}
	if _, err := db.Exec(`UPDATE p_agent_thread SET state='completing' WHERE id=?`, parentThread); err != nil {
		t.Fatal(err)
	}
	if _, err := m.resolveCreator(ctx, agentCaller, "", "", "ws_fixture"); reason(err) != "creator_thread_unavailable" {
		t.Fatalf("completing父线程仍可创建子线程: %v", err)
	}
}

type nativeModeRuntime struct{ runtime.Runtime }

func (r nativeModeRuntime) Info() runtime.Info {
	info := r.Runtime.Info()
	info.Caps.Approvals.NativeModes = []string{"supervised"}
	return info
}

type readyBackend struct{ closedBackend }

func (readyBackend) Probe(context.Context) (sandbox.Status, error) {
	return sandbox.Status{Ready: true}, nil
}
