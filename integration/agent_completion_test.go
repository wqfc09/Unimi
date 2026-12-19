package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/plugins/agent"
	"github.com/wqfc09/unimi/plugins/collaboration-collab"
	_ "modernc.org/sqlite"
)

func TestCompletionUnknownThenReleasedAndReconciled(t *testing.T) {
	ctx := context.Background()
	db, h, m, in := completionFixture(t)
	calls := 0
	h.cleanup = func(ctx context.Context, b agent.CompletionBinding, w host.WorkHandle) error {
		calls++
		if b.Thread != in.Thread || b.StartWork != "wrk_fixture" || b.CreatorRef == "" || b.Runtime.ID == "" {
			t.Fatalf("清理引用并非持久线程事实: %+v", b)
		}
		var state string
		if err := db.QueryRowContext(ctx, `SELECT state FROM p_agent_thread WHERE id=?`, in.Thread).Scan(&state); err != nil || state != "completing" {
			t.Fatal("清理前没有冻结执行", state, err)
		}
		if completionCount(t, db, "p_collab_note") != 1 {
			t.Fatal("清理前未保存最终交接")
		}
		if calls == 1 {
			return errs.New(errs.UnknownOutcome, "tree_stop_unknown", "未确认整树停止")
		}
		return nil
	}
	w1 := &completionWork{id: ids.NewWork()}
	if _, err := h.complete(ctx, in, w1); completionReason(err) != "agent_cleanup_pending" {
		t.Fatal(err)
	}
	var state string
	var completed any
	if err := db.QueryRow(`SELECT state,completed_at FROM p_agent_thread WHERE id=?`, in.Thread).Scan(&state, &completed); err != nil || state != "completing" || completed != nil {
		t.Fatal("未知清理被当作成功", state, completed, err)
	}
	if _, err := h.defs["agent.turn.start"].Handler(ctx, agent.TurnInput{Thread: in.Thread, Message: "继续工作"}, nil); completionReason(err) != "thread_unavailable" {
		t.Fatal("收尾仍接受执行", err)
	}
	h.runtimeCalls = 0
	observed, err := m.Reconcile(ctx, []host.WorkRecord{w1.record()})
	if err != nil || len(observed) != 1 || observed[0].State != host.ObservationUnknown {
		t.Fatal("未知清理触发恢复", observed, err)
	}
	w2 := &completionWork{id: ids.NewWork()}
	value, err := h.complete(ctx, agent.CompleteInput{Thread: in.Thread}, w2)
	if err != nil {
		t.Fatal(err)
	}
	out := value.(agent.CompleteOutput)
	if out.State != "ended" || out.Note == "" || out.CompletedAt == 0 || calls != 2 {
		t.Fatal(out, calls)
	}
	if completionCount(t, db, "p_collab_note") != 1 || completionCount(t, db, "p_agent_completion") != 1 || completionCount(t, db, "p_agent_thread") != 1 {
		t.Fatal("重试重复交接或丢失历史")
	}
	var eventCount int
	var body string
	if err := db.QueryRow(`SELECT count(*),coalesce(max(data),'') FROM p_agent_test_outbox WHERE type='agent.thread.completed'`).Scan(&eventCount, &body); err != nil || eventCount != 1 {
		t.Fatal(eventCount, body, err)
	}
	var notification map[string]any
	if err := json.Unmarshal([]byte(body), &notification); err != nil || notification["creator_ref"] == "" || notification["note"] != out.Note {
		t.Fatal(notification, err)
	}
	// 重开同一 SQLite，移除运行时，旧 unknown Work 与重试 Work 都可核对已完成事实。
	closeCompletionModule(t, m)
	h.store = completionStore{db: completionDB(t, h.path)}
	reopened := agent.New(h.config)
	if err := reopened.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeCompletionModule(t, reopened) })
	observed, err = reopened.Reconcile(ctx, []host.WorkRecord{w1.record(), w2.record()})
	if err != nil || len(observed) != 2 {
		t.Fatal(observed, err)
	}
	for _, observation := range observed {
		if observation.State != host.ObservationSucceeded || observation.Evidence == nil {
			t.Fatal(observation)
		}
	}
	duplicate, err := h.complete(ctx, agent.CompleteInput{Thread: in.Thread}, &completionWork{id: ids.NewWork()})
	if err != nil || duplicate.(agent.CompleteOutput) != out || calls != 2 || h.runtimeCalls != 0 {
		t.Fatal("重复请求重复清理或执行", duplicate, calls, err)
	}
}

func TestCompletionRejectsMissingWiringPlanAndForeignManager(t *testing.T) {
	ctx := context.Background()
	db, h, m, in := completionFixture(t)
	unwired := agent.New(agent.Config{})
	if err := unwired.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeCompletionModule(t, unwired) })
	w := &completionWork{id: ids.NewWork()}
	if _, err := h.complete(ctx, in, w); completionReason(err) != "completion_cleanup_unavailable" || completionCount(t, db, "p_agent_completion") != 0 {
		t.Fatal("缺少真实清理器却进入收尾", err)
	}
	for _, def := range m.Definitions() {
		h.defs[def.Name] = def
	}
	h.cleanup = func(context.Context, agent.CompletionBinding, host.WorkHandle) error {
		t.Fatal("前提失败却执行清理")
		return nil
	}
	if _, err := h.complete(ctx, agent.CompleteInput{Thread: in.Thread}, w); completionReason(err) != "plan_unreconciled" {
		t.Fatal(err)
	}
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_foreign", AgentThread: string(ids.NewThread())}
	if _, err := h.complete(ctx, in, w); completionReason(err) != "completion_manager_required" {
		t.Fatal("其他Agent跨管理关系收尾", err)
	}
	h.caller = nil
	if _, err := db.Exec(`UPDATE p_collab_plan SET session=? WHERE id=?`, string(ids.NewThread()), in.Plan); err != nil {
		t.Fatal(err)
	}
	if _, err := h.complete(ctx, in, w); completionReason(err) != "plan_unreconciled" || completionCount(t, db, "p_agent_completion") != 0 {
		t.Fatal("借用其他线程计划", err)
	}
	if _, err := db.Exec(`UPDATE p_agent_thread SET creator_ref=NULL WHERE id=?`, in.Thread); err != nil {
		t.Fatal(err)
	}
	if _, err := h.complete(ctx, in, w); completionReason(err) != "creator_ref_required" {
		t.Fatal("缺创建者默认转交用户", err)
	}
}

func TestCompletionSelfAndCreatorMustSettleChildren(t *testing.T) {
	ctx := context.Background()
	db, h, _, in := completionFixture(t)
	child := string(ids.NewThread())
	if _, err := db.Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,creator_ref,state,started_at) SELECT ? ,identity,instance,node,workspace,id,'idle',started_at FROM p_agent_thread WHERE id=?`, child, in.Thread); err != nil {
		t.Fatal(err)
	}
	h.cleanup = func(context.Context, agent.CompletionBinding, host.WorkHandle) error { return nil }
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_self", AgentThread: in.Thread}
	if _, err := h.complete(ctx, in, &completionWork{id: ids.NewWork()}); completionReason(err) != "children_pending" {
		t.Fatal("创建者丢弃未收尾子线程", err)
	}
	if _, err := db.Exec(`UPDATE p_agent_thread SET state='ended',completed_at=? WHERE id=?`, time.Now().UnixMilli(), child); err != nil {
		t.Fatal(err)
	}
	if _, err := h.complete(ctx, in, &completionWork{id: ids.NewWork()}); err != nil {
		t.Fatal("合法自身提交失败", err)
	}
	// 独立线程由直接创建者管理，沿用真实本机运行实例与Workspace绑定。
	db2, h2, _, in2 := completionFixture(t)
	parent := string(ids.NewThread())
	if _, err := db2.Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,creator_ref,state,started_at) SELECT ?,identity,instance,node,workspace,creator_ref,'idle',started_at FROM p_agent_thread WHERE id=?`, parent, in2.Thread); err != nil {
		t.Fatal(err)
	}
	if _, err := db2.Exec(`UPDATE p_agent_thread SET creator_ref=? WHERE id=?`, parent, in2.Thread); err != nil {
		t.Fatal(err)
	}
	h2.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_parent", AgentThread: parent}
	h2.cleanup = func(context.Context, agent.CompletionBinding, host.WorkHandle) error { return nil }
	if _, err := h2.complete(ctx, in2, &completionWork{id: ids.NewWork()}); err != nil {
		t.Fatal("合法创建者管理失败", err)
	}
}

type completionHost struct {
	host.Host
	store           host.Store
	defs            map[string]op.Def
	workspace, path string
	caller          *host.CallerInfo
	cleanup         agent.CompletionCleanup
	config          agent.Config
	runtimeCalls    int
}

func (h *completionHost) RegisterOp(def op.Def) error               { h.defs[def.Name] = def; return nil }
func (h *completionHost) Store() host.Store                         { return h.store }
func (h *completionHost) Principal(context.Context) (string, error) { return "prn_fixture", nil }
func (h *completionHost) Caller(context.Context) (host.CallerInfo, error) {
	if h.caller != nil {
		return *h.caller, nil
	}
	return host.CallerInfo{Principal: "prn_fixture", Client: "cli_fixture"}, nil
}
func (h *completionHost) Roles(string) ([]host.RoleRef, error) {
	h.runtimeCalls++
	return nil, errors.New("收尾对账不得访问运行时")
}
func (h *completionHost) Resources() host.ResourceReader { return h }
func (h *completionHost) Get(_ context.Context, ref host.ResourceRef) (host.Resource, error) {
	if ref.Kind == "workspace" && ref.ID == h.workspace {
		return host.Resource{Kind: "workspace", ID: ref.ID, Data: []byte(`{"state":"active"}`)}, nil
	}
	if ref.Kind == "node" && ref.ID == "node_fixture" && ref.Workspace == h.workspace {
		data, err := json.Marshal(host.NodeData{IsSelf: true, State: "trusted", Lifecycle: "resident"})
		return host.Resource{Kind: "node", ID: ref.ID, Data: data}, err
	}
	return host.Resource{}, errs.New(errs.PermissionDenied, "resource_denied", "不可访问的示例资源")
}
func (h *completionHost) complete(ctx context.Context, in agent.CompleteInput, w host.WorkHandle) (any, error) {
	return h.defs["agent.thread.complete"].Handler(ctx, in, w)
}
func (h *completionHost) Call(ctx context.Context, req op.Request) op.Result {
	switch req.Name {
	case "workspace.status":
		return op.Result{Data: map[string]any{"workspace": map[string]string{"id": h.workspace, "authority_node": "node_fixture", "authority_state": "online", "state": "active"}}}
	}
	def, ok := h.defs[req.Name]
	if !ok {
		return op.Result{Err: errs.New(errs.NotFound, "fixture_op_missing", "未登记示例操作")}
	}
	value := reflect.New(reflect.TypeOf(def.Input))
	if err := json.Unmarshal(req.Args, value.Interface()); err != nil {
		return op.Result{Err: errs.Normalize(err)}
	}
	result, err := def.Handler(ctx, value.Elem().Interface(), nil)
	if err != nil {
		return op.Result{Err: errs.Normalize(err)}
	}
	return op.Result{Data: result}
}

func completionFixture(t *testing.T) (*sql.DB, *completionHost, *agent.Module, agent.CompleteInput) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "completion.db")
	db := completionDB(t, path)
	if _, err := db.Exec(`CREATE TABLE p_agent_test_outbox(id TEXT,type TEXT,resource TEXT,seq INTEGER,data TEXT)`); err != nil {
		t.Fatal(err)
	}
	h := &completionHost{store: completionStore{db}, defs: map[string]op.Def{}, workspace: "ws_fixture", path: path}
	h.config = agent.Config{Instances: []agent.InstanceConfig{{ID: "rti_fixture", Driver: "pi", Node: "node_fixture", Provider: "fixture", Enabled: true}}, CompletionCleanup: func(ctx context.Context, b agent.CompletionBinding, w host.WorkHandle) error {
		return h.cleanup(ctx, b, w)
	}}
	m := agent.New(h.config)
	if err := m.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeCompletionModule(t, m) })
	thread := string(ids.NewThread())
	if _, err := db.Exec(`INSERT INTO p_agent_identity(id,label,instance,workspace,model,mode,created_at) VALUES('agt_fixture','示例身份','rti_fixture','ws_fixture','fixture','fixture',?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,creator_ref,state,started_at,runtime_instance,runtime_id,native_id,work) VALUES(?,'agt_fixture','rti_fixture','node_fixture','ws_fixture',?,'idle',?,'fixture-runtime','fixture-id','fixture-native','wrk_fixture')`, thread, string(ids.NewSession()), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	c := collab.NewWithSessionResolver(func(context.Context, string) (collab.SessionBinding, error) {
		return collab.SessionBinding{Workspace: h.workspace, Active: true}, nil
	})
	if err := c.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	planID := string(ids.NewPlan())
	if _, err := db.Exec(`INSERT INTO p_collab_plan(id,workspace,session,goal,state,version,created_at,updated_at) VALUES(?,?,?,'已核实示例任务','done',1,?,?)`, planID, h.workspace, thread, time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO p_collab_step(plan,ordinal,title,state) VALUES(?,1,'无需变更','skipped')`, planID); err != nil {
		t.Fatal(err)
	}
	return db, h, m, agent.CompleteInput{Thread: thread, Plan: planID, Handoff: "示例已核实，无待交付变更；保留原会话与历史。"}
}
func completionDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

type completionStore struct{ db *sql.DB }

func (s completionStore) DB() *sql.DB { return s.db }
func (s completionStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err = fn(completionTx{tx}); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

type completionTx struct{ *sql.Tx }

func (t completionTx) Emit(ctx context.Context, e event.Event) error {
	_, err := t.ExecContext(ctx, `INSERT INTO p_agent_test_outbox(id,type,resource,seq,data) VALUES(?,?,?,?,?)`, e.ID, e.Type, e.Resource, e.Seq, string(e.Data))
	return err
}
func closeCompletionModule(t *testing.T, m *agent.Module) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := m.Close(ctx); err != nil {
		t.Error(err)
	}
}
func completionCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
func completionReason(err error) string {
	var e *errs.Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}
func completionJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

type completionWork struct {
	id       ids.WorkID
	attempts []host.AttemptRecord
}

func (w *completionWork) ID() ids.WorkID             { return w.id }
func (*completionWork) Stage(string, *host.Progress) {}
func (w *completionWork) Intent(kind string, data any) (host.AttemptID, error) {
	id := ids.NewAttempt()
	w.attempts = append(w.attempts, host.AttemptRecord{ID: id, Work: w.id, Kind: kind, Intent: json.RawMessage(completionJSON(data))})
	return id, nil
}
func (*completionWork) Outcome(host.AttemptID, any, error) error { return nil }
func (*completionWork) Cancelled() <-chan struct{}               { return nil }
func (w *completionWork) record() host.WorkRecord {
	return host.WorkRecord{ID: w.id, Name: "agent.thread.complete", Attempts: w.attempts}
}
