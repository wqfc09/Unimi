package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	runtimefake "github.com/wqfc09/unimi/plugins/testing-runtime-fake"
)

func TestThreadOperationsRequireCreatorSource(t *testing.T) {
	ctx := context.Background()
	fake, err := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{
		{Kind: "approval", Prompt: "确认？"}, {Kind: "normal", Text: "排队消息"}, {Kind: "normal", Text: "新指令"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	db, h, m, thread := fixture(t, fake)
	if _, err = m.turnStart(ctx, TurnInput{Thread: thread, Message: "先等待审批"}, nil); err != nil {
		t.Fatal(err)
	}
	waiting := await(t, m, thread, func(v Thread) bool { return v.State == "waiting" && len(v.Requests) == 1 })
	creator, sibling := addControlThreads(t, db)
	if _, err = db.Exec(`UPDATE p_agent_thread SET creator_ref=? WHERE id=?`, creator, thread); err != nil {
		t.Fatal(err)
	}
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_parent", AgentThread: creator}
	if _, err = db.Exec(`UPDATE p_agent_thread SET state='completing' WHERE id=?`, creator); err != nil {
		t.Fatal(err)
	}
	if _, err = m.turnStart(ctx, TurnInput{Thread: thread, Message: "无效创建者"}, nil); reason(err) != "creator_thread_unavailable" {
		t.Fatalf("无效父线程仍可管理子线程: %v", err)
	}
	if _, err = db.Exec(`UPDATE p_agent_thread SET state='idle' WHERE id=?`, creator); err != nil {
		t.Fatal(err)
	}

	// 同 Workspace 的另一个 Agent 不能管理这个线程。
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_sibling", AgentThread: sibling}
	if _, err = m.turnStart(ctx, TurnInput{Thread: thread, Message: "越权续接"}, nil); reason(err) != "thread_creator_required" {
		t.Fatalf("同 Workspace 的兄弟 Agent 发起回合: %v", err)
	}
	if _, err = m.turnSteer(ctx, TurnInput{Thread: thread, Message: "越权插话"}, nil); reason(err) != "thread_creator_required" {
		t.Fatalf("同 Workspace 的兄弟 Agent 插话: %v", err)
	}
	if _, err = m.requestRespond(ctx, RespondInput{Request: waiting.Requests[0].ID, OptionID: "deny"}, nil); reason(err) != "thread_creator_required" {
		t.Fatalf("同 Workspace 的兄弟 Agent 回答审批: %v", err)
	}
	if _, err = m.turnInterrupt(ctx, ThreadInput{Thread: thread}, nil); reason(err) != "thread_creator_required" {
		t.Fatalf("同 Workspace 的兄弟 Agent 停止线程: %v", err)
	}

	// 子 Agent 不能自行追加指令或回答自己的审批，但可以请求停止自己的回合。
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_child", AgentThread: thread}
	if _, err = m.turnStart(ctx, TurnInput{Thread: thread, Message: "自行续接"}, nil); reason(err) != "thread_creator_required" {
		t.Fatalf("子 Agent 自行开始额外回合: %v", err)
	}
	if _, err = m.turnSteer(ctx, TurnInput{Thread: thread, Message: "自行插话"}, nil); reason(err) != "thread_creator_required" {
		t.Fatalf("子 Agent 自行插话: %v", err)
	}
	if _, err = m.requestRespond(ctx, RespondInput{Request: waiting.Requests[0].ID, OptionID: "deny"}, nil); reason(err) != "thread_creator_required" {
		t.Fatalf("子 Agent 回答自己的审批: %v", err)
	}
	if _, err = m.turnInterrupt(ctx, ThreadInput{Thread: thread}, nil); reason(err) != "interrupt_unsupported" {
		t.Fatalf("Agent 自身停止请求未进入运行时: %v", err)
	}

	// 缺创建者路由的历史线程不能被 Agent 来源冒充管理。
	if _, err = db.Exec(`UPDATE p_agent_thread SET creator_ref=NULL WHERE id=?`, thread); err != nil {
		t.Fatal(err)
	}
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_sibling", AgentThread: sibling}
	if _, err = m.turnStart(ctx, TurnInput{Thread: thread, Message: "历史线程冒用"}, nil); reason(err) != "thread_creator_required" {
		t.Fatalf("缺少 creator_ref 的历史线程被 Agent 管理: %v", err)
	}
	if _, err = db.Exec(`UPDATE p_agent_thread SET creator_ref=? WHERE id=?`, creator, thread); err != nil {
		t.Fatal(err)
	}

	// 登记的创建者可排队、回答审批並在空闲后发出明确的新指令。
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_parent", AgentThread: creator}
	queued, err := m.turnSteer(ctx, TurnInput{Thread: thread, Message: "审批后再做"}, nil)
	if err != nil || queued.(TurnOutput).State != "queued" {
		t.Fatalf("创建者消息未排队: %+v %v", queued, err)
	}
	if _, err = m.requestRespond(ctx, RespondInput{Request: waiting.Requests[0].ID, OptionID: "deny"}, nil); err != nil {
		t.Fatalf("创建者不能回答子 Agent 的审批: %v", err)
	}
	await(t, m, thread, func(v Thread) bool { return v.State == "idle" && len(v.Turns) == 2 && terminal(v.Turns[1].State) })
	if _, err = m.turnStart(ctx, TurnInput{Thread: thread, Message: "创建者明确的新指令"}, nil); err != nil {
		t.Fatalf("创建者不能开始新回合: %v", err)
	}
}

func TestBackgroundClaimRequiresCapabilityAndMatchingInspect(t *testing.T) {
	for _, tc := range []struct {
		name       string
		capability bool
		observed   runtime.Observed
		want       string
	}{
		{name: "missing capability", observed: runtime.Observed{Alive: true, State: "waiting", BackgroundPending: true}, want: "background_claim_unsupported"},
		{name: "inspect mismatch", capability: true, observed: runtime.Observed{Alive: true, State: "waiting"}, want: "background_state_mismatch"},
		{name: "explicit claim", capability: true, observed: runtime.Observed{Alive: true, State: "waiting", BackgroundPending: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, err := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal"}}})
			if err != nil {
				t.Fatal(err)
			}
			db, h, m, thread := fixture(t, fake)
			creator, _ := addControlThreads(t, db)
			if _, err = db.Exec(`UPDATE p_agent_thread SET creator_ref=?,state='waiting',background_pending=1 WHERE id=?`, creator, thread); err != nil {
				t.Fatal(err)
			}
			wrapper := &backgroundClaimRuntime{Runtime: fake, capability: tc.capability, observed: tc.observed}
			h.runtime = wrapper
			h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_parent", AgentThread: creator}
			_, err = m.turnStart(context.Background(), TurnInput{Thread: thread, Message: "只发送这条新指令"}, nil)
			if tc.want != "" {
				if reason(err) != tc.want || count(t, db, "p_agent_turn") != 0 || len(wrapper.messages) != 0 {
					t.Fatalf("不可信后台状态仍创建/发送回合: err=%v turns=%d messages=%v", err, count(t, db, "p_agent_turn"), wrapper.messages)
				}
				return
			}
			if err != nil || len(wrapper.messages) != 1 || wrapper.messages[0] != "只发送这条新指令" {
				t.Fatalf("创建者新指令没有单次认领 pending: err=%v messages=%v", err, wrapper.messages)
			}
			var saved string
			if err = db.QueryRow(`SELECT i.data FROM p_agent_turn t JOIN p_agent_item i ON i.id=t.input_ref WHERE t.thread=?`, thread).Scan(&saved); err != nil {
				t.Fatal(err)
			}
			var persisted runtime.Message
			if err = json.Unmarshal([]byte(saved), &persisted); err != nil {
				t.Fatal(err)
			}
			if persisted.Text != "只发送这条新指令" || count(t, db, "p_agent_turn") != 1 {
				t.Fatalf("显式认领意图没有持久保存: data=%q turns=%d", saved, count(t, db, "p_agent_turn"))
			}
		})
	}
}

func TestTerminalThreadStatesRejectManagement(t *testing.T) {
	for _, state := range []string{"completing", "ended", "packed", "broken"} {
		if err := ensureThreadAcceptsControl(Thread{State: state}); reason(err) != "thread_unavailable" {
			t.Errorf("状态 %s 仍接受管理: %v", state, err)
		}
	}
}

func addControlThreads(t *testing.T, db *sql.DB) (string, string) {
	t.Helper()
	insert := func() string {
		id := newID("thr_")
		if _, err := db.Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,started_at) VALUES(?,'agt_fixture','rti_fixture','node_fixture','ws_fixture','idle',?)`, id, now()); err != nil {
			t.Fatal(err)
		}
		return id
	}
	return insert(), insert()
}

type backgroundClaimRuntime struct {
	runtime.Runtime
	capability bool
	observed   runtime.Observed
	messages   []string
}

func (r *backgroundClaimRuntime) Info() runtime.Info {
	info := r.Runtime.Info()
	info.Caps.Turns.BackgroundWork = r.capability
	return info
}

func (r *backgroundClaimRuntime) Inspect(context.Context, runtime.ThreadRef) (runtime.Observed, error) {
	return r.observed, nil
}

func (r *backgroundClaimRuntime) StartTurn(ctx context.Context, ref runtime.ThreadRef, in runtime.TurnInput) (runtime.TurnRef, error) {
	r.messages = append(r.messages, in.Message.Text)
	return r.Runtime.StartTurn(ctx, ref, in)
}
