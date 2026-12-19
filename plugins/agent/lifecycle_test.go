package agent

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	"github.com/wqfc09/unimi/core/contract/roles/sandbox"
	runtimefake "github.com/wqfc09/unimi/plugins/testing-runtime-fake"
	_ "modernc.org/sqlite"
)

func TestPersistentTurnsReplayAndDelta(t *testing.T) {
	ctx := context.Background()
	f, _ := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal", Text: "第一回合"}, {Kind: "normal", Text: "第二回合"}}})
	db, h, m, thread := fixture(t, f)
	for _, text := range []string{"第一次查房", "再查房"} {
		if _, err := m.turnStart(ctx, TurnInput{Thread: thread, Message: text}, nil); err != nil {
			t.Fatal(err)
		}
		await(t, m, thread, func(v Thread) bool {
			return v.State == "idle" && len(v.Turns) > 0 && terminal(v.Turns[len(v.Turns)-1].State)
		})
	}
	ref, err := m.ref(ctx, thread)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.ReadThread(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	lastTurn := snapshot.Turns[len(snapshot.Turns)-1].Turn
	if _, err = db.Exec(`UPDATE p_agent_thread SET state='running' WHERE id=?`, thread); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	err = m.apply(ctx, thread, ref, runtime.Event{Thread: ref, Turn: &lastTurn, Type: runtime.ThreadUpdated, State: "idle", Cursor: "idle-with-turn"})
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	v, err := m.get(ctx, thread, false)
	if err != nil || v.State != "idle" {
		t.Fatalf("终态回合附带idle不能恢复线程: %+v %v", v, err)
	}

	if err != nil {
		t.Fatal(err)
	}
	events, err := f.Events(ctx, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	before := count(t, db, "p_agent_test_outbox")
	m.mu.Lock()
	for ev := range events {
		if err = m.apply(ctx, thread, ref, ev); err != nil {
			m.mu.Unlock()
			t.Fatal(err)
		}
	}
	m.mu.Unlock()
	if got := count(t, db, "p_agent_item"); got != 4 {
		t.Fatalf("重放产生重复项: %d", got)
	}
	if got := count(t, db, "p_agent_test_outbox"); got != before {
		t.Fatalf("重放重复发布持久事件: %d -> %d", before, got)
	}
	var cursor string
	db.QueryRow(`SELECT runtime_cursor FROM p_agent_thread WHERE id=?`, thread).Scan(&cursor)
	forwarded := 0
	m.delta = func(ev runtime.Event) {
		if ev.Delta != "流式正文" {
			t.Error(ev)
		}
		forwarded++
	}
	if err = m.apply(ctx, thread, ref, runtime.Event{Type: runtime.TurnDelta, Thread: ref, Cursor: "delta-only", Delta: "流式正文"}); err != nil {
		t.Fatal(err)
	}
	var after string
	db.QueryRow(`SELECT runtime_cursor FROM p_agent_thread WHERE id=?`, thread).Scan(&after)
	if forwarded != 1 || after != cursor || count(t, db, "p_agent_item") != 4 || count(t, db, "p_agent_test_outbox") != before {
		t.Fatal("delta 被持久化或未转发")
	}
	closeModule(t, m)
	reopened := openDB(t, h.path)
	h.store = testStore{db: reopened}
	unreadable := &unreadableRuntime{Runtime: f}
	h.runtime = unreadable
	m = New(h.config)
	if err = m.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeModule(t, m) })
	if _, err = m.Reconcile(ctx, []host.WorkRecord{{ID: "wrk_other"}}); err != nil {
		t.Fatal(err)
	}
	if len(unreadable.cursors) != 0 {
		t.Fatal("reconciliation touched a thread outside the supplied Work batch")
	}
	if _, err = m.Reconcile(ctx, []host.WorkRecord{{ID: "wrk_fixture"}}); err != nil && reason(err) != "interrupt_unsupported" {
		t.Fatal(err)
	}
	result := await(t, m, thread, func(v Thread) bool { return v.State == "idle" && len(v.Turns) == 2 })
	if result.Turns[0].State != "completed" || count(t, reopened, "p_agent_turn") != 2 {
		t.Fatalf("恢复启动了重复回合: %+v", result)
	}
	if unreadable.readCalls != 0 || unreadable.startCalls != 0 || len(unreadable.cursors) != 1 || unreadable.cursors[0] != cursor {
		t.Fatalf("Read=false 未按持久游标续接: %+v", unreadable)
	}
	// 模拟启动意图已保存、进程返回引用尚未保存时宿主退出，Inspect 当前没有活动回合。
	m.mu.Lock()
	pending, pendingErr := m.enqueue(ctx, thread, "启动结果未知")
	m.mu.Unlock()
	if pendingErr != nil {
		t.Fatal(pendingErr)
	}
	if _, err = reopened.Exec(`UPDATE p_agent_turn SET state='starting' WHERE id=?`, pending.Turn); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Reconcile(ctx, []host.WorkRecord{{ID: "wrk_fixture"}}); err != nil {
		t.Fatal(err)
	}
	var uncertain string
	var runtimeID sql.NullString
	if err = reopened.QueryRow(`SELECT state,runtime_id FROM p_agent_turn WHERE id=?`, pending.Turn).Scan(&uncertain, &runtimeID); err != nil {
		t.Fatal(err)
	}
	if uncertain != "unknown" || runtimeID.Valid || unreadable.readCalls != 0 || unreadable.startCalls != 0 || count(t, reopened, "p_agent_turn") != 3 {
		t.Fatalf("未绑定启动意图被猜测或重发: state=%s runtime_id=%+v runtime=%+v", uncertain, runtimeID, unreadable)
	}
}
func TestApprovalQueueInterruptAndRecovery(t *testing.T) {
	ctx := context.Background()
	f, _ := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "approval", Prompt: "批准写入？", Text: "已写"}, {Kind: "normal", Text: "队列执行"}}})
	db, h, m, thread := fixture(t, f)
	if _, err := m.turnStart(ctx, TurnInput{Thread: thread, Message: "改代码"}, nil); err != nil {
		t.Fatal(err)
	}
	waiting := await(t, m, thread, func(v Thread) bool { return v.State == "waiting" && len(v.Requests) == 1 })
	if _, err := m.turnStart(ctx, TurnInput{Thread: thread, Message: "忙时直接发起"}, nil); reason(err) != "thread_busy" {
		t.Fatalf("忙时直接开始: %v", err)
	}
	queued, err := m.turnSteer(ctx, TurnInput{Thread: thread, Message: "审批后再做"}, nil)
	if err != nil || queued.(TurnOutput).State != "queued" {
		t.Fatalf("缺插话能力未排队: %v %v", queued, err)
	}
	if _, err = m.turnInterrupt(ctx, ThreadInput{Thread: thread}, nil); reason(err) != "interrupt_unsupported" {
		t.Fatalf("fake 中断应明确拒绝: %v", err)
	}
	current, err := m.get(ctx, thread, true)
	if err != nil || current.Turns[0].State != "interrupt_requested" {
		t.Fatalf("取消被误认为终止: %+v %v", current, err)
	}
	closeModule(t, m)
	m = New(h.config)
	if err = m.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeModule(t, m) })
	if _, err = m.Reconcile(ctx, []host.WorkRecord{{ID: "wrk_fixture"}}); err != nil && reason(err) != "interrupt_unsupported" {
		t.Fatal(err)
	}
	if _, err = m.requestRespond(ctx, RespondInput{Request: waiting.Requests[0].ID, OptionID: "拒绝"}, nil); reason(err) != "option_unknown" {
		t.Fatalf("显示文字被误当原始ID: %v", err)
	}
	if _, err = m.requestRespond(ctx, RespondInput{Request: waiting.Requests[0].ID, OptionID: "deny"}, nil); err != nil {
		t.Fatal(err)
	}
	final := await(t, m, thread, func(v Thread) bool { return v.State == "idle" && len(v.Turns) == 2 && v.Turns[1].State == "completed" })
	if final.Turns[0].State != "interrupted" || len(final.Requests) != 0 {
		t.Fatalf("未按运行时确认收敛: %+v", final)
	}
	if count(t, db, "p_agent_turn") != 2 {
		t.Fatal("恢复重复启动了回合")
	}
}
func TestEarlyInterruptFailureAndProductionGate(t *testing.T) {
	ctx := context.Background()
	f, _ := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "approval", Prompt: "等待"}}})
	db, h, m, thread := fixture(t, f)
	m.mu.Lock()
	tinfo, err := m.get(ctx, thread, false)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := m.enqueue(ctx, thread, "马上停")
	if err == nil {
		err = m.dispatch(ctx, tinfo, queued.Turn)
	}
	if cancel := m.watches[thread]; cancel != nil {
		cancel()
	}
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	out, err := m.turnInterrupt(ctx, ThreadInput{Thread: thread}, nil)
	if err != nil || out.(TurnOutput).State != "interrupt_requested" {
		t.Fatalf("早到取消没有保存: %+v %v", out, err)
	}
	m.mu.Lock()
	if err = m.watch(ctx, thread, f); err != nil {
		t.Fatal(err)
	}
	m.mu.Unlock()
	await(t, m, thread, func(v Thread) bool {
		var started sql.NullInt64
		db.QueryRow(`SELECT started_at FROM p_agent_turn WHERE id=?`, queued.Turn).Scan(&started)
		return started.Valid && len(v.Requests) == 1 && v.State == "waiting"
	})
	final, _ := m.get(ctx, thread, true)
	if final.Turns[0].State != "interrupt_requested" {
		t.Fatal("运行时尚未确认，回合提前终止")
	}
	h.backend = closedBackend{}
	if _, err = m.threadStart(ctx, ThreadStartInput{Identity: "agt_fixture", Task: "任务"}, nil); reason(err) != "sandbox_unavailable" {
		t.Fatalf("生产启动未拒绝关闭后端: %v", err)
	}
	if count(t, db, "p_agent_thread") != 1 {
		t.Fatal("生产拒绝仍创建了假线程")
	}
	// SDK 历史使用自己的 ID；缺少返回引用时只能从 Inspect 绑定原回合。
	if _, err = db.Exec(`UPDATE p_agent_turn SET runtime_id=NULL,native_id=NULL WHERE id=?`, queued.Turn); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Reconcile(ctx, []host.WorkRecord{{ID: "wrk_fixture"}}); err != nil && reason(err) != "interrupt_unsupported" {
		t.Fatal(err)
	}
	var rid string
	db.QueryRow(`SELECT runtime_id FROM p_agent_turn WHERE id=?`, queued.Turn).Scan(&rid)
	if rid == "" || rid == queued.Turn {
		t.Fatalf("统一运行时 ID 被推定成 Unimi ID: %q", rid)
	}
}

func fixture(t *testing.T, r runtime.Runtime) (*sql.DB, *testHost, *Module, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.db")
	db := openDB(t, path)
	if _, err := db.Exec(`CREATE TABLE p_agent_test_outbox(id TEXT PRIMARY KEY,type TEXT,resource TEXT,seq INTEGER,data TEXT)`); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Instances: []InstanceConfig{{ID: "rti_fixture", Driver: "pi", Node: "node_fixture", Label: "隔离替身", Provider: "isolated-test", Enabled: true}}, ComputeNodes: []string{"node_fixture"}, StorageNodes: []string{"node_fixture"}}
	h := &testHost{store: testStore{db: db}, runtime: r, config: cfg, path: path}
	m := New(cfg)
	if err := m.Provision(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	ref, err := r.StartThread(context.Background(), runtime.ThreadSpec{Identity: "agt_fixture", Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO p_agent_identity(id,label,instance,workspace,model,mode,created_at) VALUES('agt_fixture','仅测试','rti_fixture','ws_fixture','default','',?)`, now()); err != nil {
		t.Fatal(err)
	}
	id := newID("thr_")
	if _, err = db.Exec(`INSERT INTO p_agent_thread(id,identity,instance,native_id,node,workspace,state,started_at,runtime_instance,runtime_id,work) VALUES(?,'agt_fixture','rti_fixture',?,'node_fixture','ws_fixture','idle',?,?,?,'wrk_fixture')`, id, ref.NativeID, now(), ref.Instance, ref.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeModule(t, m) })
	return db, h, m, id
}
func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}
func closeModule(t *testing.T, m *Module) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := m.Close(ctx); err != nil {
		t.Error(err)
	}
}
func await(t *testing.T, m *Module, id string, check func(Thread) bool) Thread {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		value, err := m.get(context.Background(), id, false)
		observationErr := m.watchErr[id]
		m.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if check(value) {
			return value
		}
		if observationErr != nil && !strings.Contains(observationErr.Error(), "不支持回合中断") {
			t.Fatal(observationErr)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("等待持久投影超时")
	return Thread{}
}
func count(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
func reason(err error) string {
	var e *errs.Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

type testHost struct {
	store   host.Store
	runtime runtime.Runtime
	backend sandbox.Backend
	config  Config
	path    string
	caller  *host.CallerInfo
}

func (*testHost) RegisterOp(op.Def) error       { return nil }
func (*testHost) ProvideRole(string, any) error { return errors.New("测试不登记运行时") }
func (*testHost) AddGate(host.Gate) error       { return nil }
func (*testHost) Call(context.Context, op.Request) op.Result {
	return op.Result{Err: errs.New(errs.Precondition, "unavailable", "测试没有生产子操作")}
}
func (*testHost) Principal(context.Context) (string, error) { return "prn_fixture", nil }
func (h *testHost) Caller(context.Context) (host.CallerInfo, error) {
	if h.caller != nil {
		return *h.caller, nil
	}
	return host.CallerInfo{Principal: "prn_fixture", Client: "cli_fixture"}, nil
}
func (h *testHost) Role(name string) (any, error) {
	if name == sandbox.Role && h.backend != nil {
		return h.backend, nil
	}
	return nil, errs.New(errs.Precondition, "role_missing", "测试角色缺失")
}
func (h *testHost) Roles(name string) ([]host.RoleRef, error) {
	if name == runtime.Role {
		return []host.RoleRef{{Provider: "isolated-test", Impl: h.runtime}}, nil
	}
	return nil, errors.New("角色缺失")
}
func (h *testHost) Store() host.Store              { return h.store }
func (h *testHost) Resources() host.ResourceReader { return h }
func (h *testHost) Get(_ context.Context, ref host.ResourceRef) (host.Resource, error) {
	if ref.Kind == "workspace" && ref.ID == "ws_fixture" {
		return host.Resource{Kind: "workspace", ID: ref.ID, Data: []byte(`{"state":"active","latest_snapshot":"snap_fixture"}`)}, nil
	}
	if ref.Kind == "snapshot" && ref.Workspace == "ws_fixture" && ref.ID == "snap_fixture" {
		return host.Resource{Kind: "snapshot", ID: ref.ID, Data: []byte(`{"workspace":"ws_fixture","abandoned":false}`)}, nil
	}
	return host.Resource{}, errs.New(errs.PermissionDenied, "resource_denied", "不可访问的测试资源")
}
func (h *testHost) Events() host.Emitter { return nil }
func (h *testHost) Lease(context.Context, string, time.Duration) (host.Lease, error) {
	return nil, errors.New("无租约")
}
func (h *testHost) Secrets() host.SecretReader { return nil }
func (h *testHost) Config(any) error           { return nil }

type testStore struct{ db *sql.DB }

func (s testStore) DB() *sql.DB { return s.db }
func (s testStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err = fn(testTx{tx}); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

type testTx struct{ *sql.Tx }

func (t testTx) Emit(ctx context.Context, ev event.Event) error {
	_, err := t.ExecContext(ctx, `INSERT INTO p_agent_test_outbox(id,type,resource,seq,data) VALUES(?,?,?,?,?)`, ev.ID, ev.Type, ev.Resource, ev.Seq, string(ev.Data))
	return err
}

type closedBackend struct{ sandbox.Backend }

func (closedBackend) Probe(context.Context) (sandbox.Status, error) {
	return sandbox.Status{Ready: false, Reason: "durable_supervisor_unavailable"}, nil
}

// unreadableRuntime 保留真实 fake 事件与 Inspect，仅明确关闭历史读取能力。
type unreadableRuntime struct {
	runtime.Runtime
	readCalls, startCalls int
	cursors               []string
}

func (r *unreadableRuntime) Info() runtime.Info {
	info := r.Runtime.Info()
	info.Caps.Threads.Read = false
	return info
}
func (r *unreadableRuntime) ReadThread(context.Context, runtime.ThreadRef) (runtime.ThreadSnapshot, error) {
	r.readCalls++
	return runtime.ThreadSnapshot{}, errs.New(errs.Unavailable, "read_unsupported", "此运行时不提供历史读取")
}
func (r *unreadableRuntime) StartThread(ctx context.Context, spec runtime.ThreadSpec) (runtime.ThreadRef, error) {
	r.startCalls++
	return r.Runtime.StartThread(ctx, spec)
}
func (r *unreadableRuntime) StartTurn(ctx context.Context, ref runtime.ThreadRef, in runtime.TurnInput) (runtime.TurnRef, error) {
	r.startCalls++
	return r.Runtime.StartTurn(ctx, ref, in)
}
func (r *unreadableRuntime) Events(ctx context.Context, ref runtime.ThreadRef, cursor string) (<-chan runtime.Event, error) {
	r.cursors = append(r.cursors, cursor)
	return r.Runtime.Events(ctx, ref, cursor)
}
