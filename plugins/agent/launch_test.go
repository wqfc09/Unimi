package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	"github.com/wqfc09/unimi/core/contract/slots"
	runtimefake "github.com/wqfc09/unimi/plugins/testing-runtime-fake"
)

func TestLaunchKeepsOriginalWorkUntilComplete(t *testing.T) {
	ctx := context.Background()
	h, m, r, prepared := launchFixture(t)
	w := &launchWork{id: ids.NewWork()}
	finished := make(chan launchResult, 1)
	go func() {
		value, err := m.threadStart(ctx, ThreadStartInput{Identity: "agt_fixture", Task: "首个查房任务"}, w)
		finished <- launchResult{value, err}
	}()
	b := <-prepared
	current := await(t, m, b.Thread, func(thread Thread) bool {
		return thread.State == "idle" && len(thread.Turns) == 1 && thread.Turns[0].State == "completed"
	})
	if current.Work != string(w.ID()) || r.starts.Load() != 2 || r.turns.Load() != 1 {
		t.Fatal("原始任务或唯一首回合绑定错误", current, r.starts.Load(), r.turns.Load())
	}
	select {
	case result := <-finished:
		t.Fatal("普通回合结束提前结束原Work", result)
	default:
	}
	if _, err := m.threadComplete(ctx, CompleteInput{Thread: b.Thread, Plan: h.plan, Handoff: "查房结束，保留历史。"}, &launchWork{id: ids.NewWork()}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-finished:
		if result.err != nil || result.value.(Thread).State != "ended" || result.value.(Thread).Work != string(w.ID()) {
			t.Fatal(result)
		}
	case <-time.After(time.Second):
		t.Fatal("complete没有唤醒原Work")
	}
	if strings.Contains(encode(w.record()), "synthetic-token") || r.turns.Load() != 1 {
		t.Fatal("临时授权进入持久意图或重复首回合")
	}
}

func TestLaunchPersistsReplicaBindingForCompletion(t *testing.T) {
	h, m, r, prepared := launchFixture(t)
	m.config.ReplicaResolver = func(_ context.Context, b ThreadPreparation) (ReplicaBinding, error) {
		return ReplicaBinding{ID: "rep_fixture", Baseline: "base_fixture", Owner: b.Thread, Lease: "ls_fixture"}, nil
	}
	var cleaned ReplicaBinding
	m.config.CompletionCleanup = func(ctx context.Context, b CompletionBinding, _ host.WorkHandle) error {
		cleaned = b.Replica
		return r.EndThread(ctx, b.Runtime)
	}
	w := &launchWork{id: ids.NewWork()}
	finished := make(chan launchResult, 1)
	go func() {
		value, err := m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "绑定副本"}, w)
		finished <- launchResult{value, err}
	}()
	b := <-prepared
	await(t, m, b.Thread, func(thread Thread) bool { return thread.State == "idle" })
	var replicaID, baseline, owner, lease string
	if err := h.store.DB().QueryRow(`SELECT coalesce(replica_id,''),coalesce(replica_baseline,''),coalesce(replica_owner,''),coalesce(replica_lease,'') FROM p_agent_thread WHERE id=?`, b.Thread).Scan(&replicaID, &baseline, &owner, &lease); err != nil {
		t.Fatal(err)
	}
	if replicaID != "rep_fixture" || baseline != "base_fixture" || owner != b.Thread || lease != "ls_fixture" {
		t.Fatalf("replica binding not persisted: %q %q %q %q", replicaID, baseline, owner, lease)
	}
	if _, err := m.threadComplete(context.Background(), CompleteInput{Thread: b.Thread, Plan: h.plan, Handoff: "副本绑定已验证"}, &launchWork{id: ids.NewWork()}); err != nil {
		t.Fatal(err)
	}
	result := <-finished
	if result.err != nil || cleaned.ID != "rep_fixture" || cleaned.Owner != b.Thread {
		t.Fatalf("cleanup binding=%+v result=%+v", cleaned, result)
	}
}

func TestLaunchBindsComputeAndStorageSlots(t *testing.T) {
	h, m, _, prepared := launchFixture(t)
	w := &launchWork{id: ids.NewWork()}
	finished := make(chan launchResult, 1)
	go func() {
		value, err := m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "记录三槽位"}, w)
		finished <- launchResult{value, err}
	}()
	b := <-prepared
	if b.ComputeMode != slots.ModeAuto || b.ComputeNode != "node_fixture" || b.StorageNode != "node_fixture" || b.Selection == nil || b.Selection.SelectedNode != "node_fixture" || b.Selection.Cost == "" || len(b.Selection.Candidates) != 1 || b.Selection.Candidates[0].Reason != "selected" {
		t.Fatalf("线程没有绑定独立的 Compute/Storage 槽位: %+v", b)
	}
	await(t, m, b.Thread, func(thread Thread) bool { return thread.State == "idle" })
	var mode, compute, storage, selection string
	if err := h.store.DB().QueryRow(`SELECT compute_mode,coalesce(compute_node,''),coalesce(storage_node,''),slot_selection FROM p_agent_thread WHERE id=?`, b.Thread).Scan(&mode, &compute, &storage, &selection); err != nil {
		t.Fatal(err)
	}
	var records []slots.SelectionRecord
	if err := json.Unmarshal([]byte(selection), &records); err != nil {
		t.Fatal(err)
	}
	if mode != string(slots.ModeAuto) || compute != "node_fixture" || storage != "node_fixture" || len(records) != 1 || records[0].Slot != "compute" {
		t.Fatalf("三槽位选择记录未持久化: %s %s %s %s", mode, compute, storage, selection)
	}
	if _, err := m.threadComplete(context.Background(), CompleteInput{Thread: b.Thread, Plan: h.plan, Handoff: "三槽位已验证"}, &launchWork{id: ids.NewWork()}); err != nil {
		t.Fatal(err)
	}
	if result := <-finished; result.err != nil {
		t.Fatal(result.err)
	}
}

func TestLaunchRejectsCrossNodeComputeBeforePersistence(t *testing.T) {
	h, m, _, _ := launchFixture(t)
	_, err := m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "缺失 Storage 引用", SourceNode: "node_source"}, &launchWork{id: ids.NewWork()})
	if reason(err) != "storage_preparation_reference_incomplete" {
		t.Fatalf("不完整的跨节点 Storage 引用未拒绝: %v", err)
	}
	_, err = m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "冲突节点", ComputeNode: "node_a", Node: "node_b"}, &launchWork{id: ids.NewWork()})
	if reason(err) != "compute_node_conflict" {
		t.Fatalf("compute_node 与 node 冲突未拒绝: %v", err)
	}
	_, err = m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "agent 节点提示", ComputeMode: string(slots.ModeAgent), ComputeNode: "node_fixture"}, &launchWork{id: ids.NewWork()})
	if reason(err) != "compute_node_conflict" {
		t.Fatalf("agent 模式不应绕过候选选择: %v", err)
	}
	_, err = m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "远端算力", ComputeMode: string(slots.ModeExplicit), ComputeNode: "node_remote"}, &launchWork{id: ids.NewWork()})
	if reason(err) != "capability_unavailable" || errs.Normalize(err).Code != errs.Unavailable {
		t.Fatalf("跨 Node 算力应明确 unavailable: %v", err)
	}
	if count(t, h.store.DB(), "p_agent_thread") != 1 {
		t.Fatal("算力不可用时仍持久化了线程")
	}
}

func TestLaunchRejectsCrossNodeStorageWithoutReplicaPreparer(t *testing.T) {
	h, m, _, _ := launchFixture(t)
	m.config.ReplicaPreparer = nil
	_, err := m.threadStart(context.Background(), ThreadStartInput{
		Identity: "agt_fixture", Task: "不得回退随机副本", SourceNode: "node_source", TargetNode: "node_fixture", Revision: "sha256:fixture",
	}, &launchWork{id: ids.NewWork()})
	if reason(err) != "replica_preparation_unavailable" || errs.Normalize(err).Code != errs.Unavailable {
		t.Fatalf("缺少跨节点 Replica 准备器时未明确拒绝: %v", err)
	}
	if count(t, h.store.DB(), "p_agent_thread") != 1 {
		t.Fatal("Replica 准备器缺失时仍持久化了线程")
	}
}

func TestLaunchAgentComputeUsesAuthorizedCandidate(t *testing.T) {
	h, m, _, prepared := launchFixture(t)
	w := &launchWork{id: ids.NewWork()}
	finished := make(chan launchResult, 1)
	go func() {
		value, err := m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "受限候选算力", ComputeMode: string(slots.ModeAgent)}, w)
		finished <- launchResult{value, err}
	}()
	b := <-prepared
	if b.ComputeMode != slots.ModeAgent || b.ComputeNode != "node_fixture" || b.Selection == nil || b.Selection.Rule != "agent_authorized_candidates" {
		t.Fatalf("agent 模式未从可信候选中选择: %+v", b)
	}
	await(t, m, b.Thread, func(thread Thread) bool { return thread.State == "idle" })
	if _, err := m.threadComplete(context.Background(), CompleteInput{Thread: b.Thread, Plan: h.plan, Handoff: "候选算力已验证"}, &launchWork{id: ids.NewWork()}); err != nil {
		t.Fatal(err)
	}
	if result := <-finished; result.err != nil {
		t.Fatal(result.err)
	}
}

func TestLaunchPropagatesExplicitStorageReference(t *testing.T) {
	h, m, _, prepared := launchFixture(t)
	w := &launchWork{id: ids.NewWork()}
	finished := make(chan launchResult, 1)
	go func() {
		value, err := m.threadStart(context.Background(), ThreadStartInput{
			Identity: "agt_fixture", Task: "显式跨节点快照", SourceNode: "node_source", TargetNode: "node_fixture", Revision: "sha256:fixture",
		}, w)
		finished <- launchResult{value, err}
	}()
	b := <-prepared
	if b.SourceNode != "node_source" || b.TargetNode != "node_fixture" || b.Revision != "sha256:fixture" || b.StorageNode != "node_fixture" {
		t.Fatalf("显式 Storage 引用没有传到可信准备器: %+v", b)
	}
	await(t, m, b.Thread, func(thread Thread) bool { return thread.State == "idle" })
	if _, err := m.threadComplete(context.Background(), CompleteInput{Thread: b.Thread, Plan: h.plan, Handoff: "显式 Storage 引用已验证"}, &launchWork{id: ids.NewWork()}); err != nil {
		t.Fatal(err)
	}
	if result := <-finished; result.err != nil {
		t.Fatal(result.err)
	}
}

func TestLaunchUnknownPreparationOrStartNeverReissued(t *testing.T) {
	for _, phase := range []string{"prepare", "start"} {
		t.Run(phase, func(t *testing.T) {
			h, m, r, prepared := launchFixture(t)
			prepare := m.config.PrepareThread
			var preparations atomic.Int32
			m.config.PrepareThread = func(ctx context.Context, b *ThreadPreparation, w host.WorkHandle) (runtime.Runtime, runtime.ThreadSpec, error) {
				preparations.Add(1)
				if phase == "prepare" {
					prepared <- *b
					return nil, runtime.ThreadSpec{}, errs.New(errs.UnknownOutcome, "fixture_prepare_lost", "准备结果丢失")
				}
				return prepare(ctx, b, w)
			}
			r.startUnknown = phase == "start"
			w := &launchWork{id: ids.NewWork()}
			if _, err := m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "结果未知的任务"}, w); errs.Normalize(err).Code != errs.UnknownOutcome {
				t.Fatal(err)
			}
			b := <-prepared
			for range 2 {
				observed, err := m.Reconcile(context.Background(), []host.WorkRecord{w.record()})
				if len(observed) != 1 || observed[0].State != host.ObservationUnknown || reason(err) != "agent_start_pending" {
					t.Fatal(observed, err)
				}
			}
			var queued int
			if err := h.store.DB().QueryRow(`SELECT count(*) FROM p_agent_turn WHERE thread=? AND state='queued'`, b.Thread).Scan(&queued); err != nil || queued != 1 || preparations.Load() != 1 || r.turns.Load() != 0 || r.resumes.Load() != 0 {
				t.Fatal("未知准备或启动被重发", queued, preparations.Load(), r.turns.Load(), r.resumes.Load(), err)
			}
			expectedStarts := int32(1)
			if phase == "start" {
				expectedStarts++
			}
			if r.starts.Load() != expectedStarts {
				t.Fatal(r.starts.Load())
			}
		})
	}
}

func TestRecoveryFinalizesReplicaBindingBeforeRuntimeReference(t *testing.T) {
	h, m, _, _ := launchFixture(t)
	var recovered CompletionBinding
	m.config.ReplicaRecovery = func(_ context.Context, binding CompletionBinding) error {
		recovered = binding
		return nil
	}
	thread := newID("thr_")
	if _, err := h.store.DB().Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,work,started_at,replica_id,replica_baseline,replica_owner,replica_lease) VALUES(?,?,?,?,?,'starting',?,?,?, ?,?,?)`, thread, "agt_fixture", "rti_fixture", "node_fixture", "ws_fixture", "wrk_recovery", now(), "rep_fixture", "base_fixture", thread, "ls_fixture"); err != nil {
		t.Fatal(err)
	}
	observed, err := m.Reconcile(context.Background(), []host.WorkRecord{{ID: "wrk_recovery"}})
	if err != nil || len(observed) != 1 || observed[0].State != host.ObservationUnknown || recovered.Replica.ID != "rep_fixture" || recovered.Replica.Owner != thread {
		t.Fatalf("Replica finalizer 未被调用: observed=%+v err=%v binding=%+v", observed, err, recovered)
	}
	var state string
	if err := h.store.DB().QueryRow(`SELECT state FROM p_agent_thread WHERE id=?`, thread).Scan(&state); err != nil || state != "broken" {
		t.Fatalf("线程清理后状态未收敛: %q %v", state, err)
	}
}

func TestRecoveryRebindsReplicaFromStartWorkBeforeFinalizing(t *testing.T) {
	h, m, _, _ := launchFixture(t)
	thread := newID("thr_")
	startWork := string(ids.NewWork())
	var resolvedWork string
	var recovered CompletionBinding
	m.config.ReplicaRecoveryBinding = func(_ context.Context, workRef, _, _ string) (ReplicaBinding, error) {
		resolvedWork = workRef
		return ReplicaBinding{ID: "rep_recovered", Baseline: "base_recovered", Owner: thread, Lease: "ls_recovered", State: "materialized"}, nil
	}
	m.config.ReplicaRecovery = func(_ context.Context, binding CompletionBinding) error {
		recovered = binding
		return nil
	}
	if _, err := h.store.DB().Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,work,started_at) VALUES(?,?,?,?,?,'starting',?,?)`, thread, "agt_fixture", "rti_fixture", "node_fixture", "ws_fixture", startWork, now()); err != nil {
		t.Fatal(err)
	}
	observed, err := m.Reconcile(context.Background(), []host.WorkRecord{{ID: ids.WorkID(startWork)}})
	if err != nil || len(observed) != 1 || observed[0].State != host.ObservationUnknown || resolvedWork != startWork || recovered.Replica.ID != "rep_recovered" || recovered.Replica.Owner != thread {
		t.Fatalf("启动 Work 绑定未恢复: observed=%+v err=%v work=%q binding=%+v", observed, err, resolvedWork, recovered)
	}
	var replicaID, baseline, owner, lease, state string
	if err := h.store.DB().QueryRow(`SELECT coalesce(replica_id,''),coalesce(replica_baseline,''),coalesce(replica_owner,''),coalesce(replica_lease,''),state FROM p_agent_thread WHERE id=?`, thread).Scan(&replicaID, &baseline, &owner, &lease, &state); err != nil {
		t.Fatal(err)
	}
	if replicaID != "rep_recovered" || baseline != "base_recovered" || owner != thread || lease != "ls_recovered" || state != "broken" {
		t.Fatalf("恢复的 Replica 绑定未持久收敛: %q %q %q %q %q", replicaID, baseline, owner, lease, state)
	}
}

func TestRecoveryRebindsReleasedReplicaWithoutLease(t *testing.T) {
	h, m, _, _ := launchFixture(t)
	thread := newID("thr_")
	startWork := string(ids.NewWork())
	var recovered CompletionBinding
	m.config.ReplicaRecoveryBinding = func(_ context.Context, workRef, workspace, owner string) (ReplicaBinding, error) {
		if workRef != startWork || workspace != "ws_fixture" || owner != thread {
			t.Fatalf("recovery binding scope mismatch: %q %q %q", workRef, workspace, owner)
		}
		return ReplicaBinding{ID: "rep_released", Baseline: "base_released", Owner: thread, State: "released"}, nil
	}
	m.config.ReplicaRecovery = func(_ context.Context, binding CompletionBinding) error {
		recovered = binding
		return nil
	}
	if _, err := h.store.DB().Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,work,started_at) VALUES(?,?,?,?,?,'starting',?,?)`, thread, "agt_fixture", "rti_fixture", "node_fixture", "ws_fixture", startWork, now()); err != nil {
		t.Fatal(err)
	}
	observed, err := m.Reconcile(context.Background(), []host.WorkRecord{{ID: ids.WorkID(startWork)}})
	if err != nil || len(observed) != 1 || observed[0].State != host.ObservationUnknown || recovered.Replica.ID != "rep_released" || recovered.Replica.State != "released" {
		t.Fatalf("released Replica 未进入幂等 finalizer: observed=%+v err=%v binding=%+v", observed, err, recovered)
	}
}

func TestRecoveryPersistsPartialReplicaBeforeResolverError(t *testing.T) {
	h, m, _, _ := launchFixture(t)
	thread := newID("thr_")
	startWork := string(ids.NewWork())
	resolverErr := errs.New(errs.UnknownOutcome, "replica_binding_reconcile_required", "fixture mirror split")
	m.config.ReplicaRecoveryBinding = func(_ context.Context, workRef, workspace, owner string) (ReplicaBinding, error) {
		if workRef != startWork || workspace != "ws_fixture" || owner != thread {
			t.Fatalf("recovery binding scope mismatch: %q %q %q", workRef, workspace, owner)
		}
		return ReplicaBinding{ID: "rep_partial", Baseline: "base_partial", Owner: thread, Lease: "ls_partial", State: "materialized"}, resolverErr
	}
	if _, err := h.store.DB().Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,work,started_at) VALUES(?,?,?,?,?,'starting',?,?)`, thread, "agt_fixture", "rti_fixture", "node_fixture", "ws_fixture", startWork, now()); err != nil {
		t.Fatal(err)
	}
	observed, err := m.Reconcile(context.Background(), []host.WorkRecord{{ID: ids.WorkID(startWork)}})
	if reason(err) != resolverErr.Reason || len(observed) != 1 || observed[0].State != host.ObservationUnknown {
		t.Fatalf("resolver error was not surfaced: observed=%+v err=%v", observed, err)
	}
	var replicaID, baseline, owner, lease string
	if err := h.store.DB().QueryRow(`SELECT coalesce(replica_id,''),coalesce(replica_baseline,''),coalesce(replica_owner,''),coalesce(replica_lease,'') FROM p_agent_thread WHERE id=?`, thread).Scan(&replicaID, &baseline, &owner, &lease); err != nil {
		t.Fatal(err)
	}
	if replicaID != "rep_partial" || baseline != "base_partial" || owner != thread || lease != "ls_partial" {
		t.Fatalf("partial Replica evidence was lost: %q %q %q %q", replicaID, baseline, owner, lease)
	}
}

func TestRecoveryBlocksAmbiguousReplicaBindingBeforeFinalizer(t *testing.T) {
	h, m, _, _ := launchFixture(t)
	thread := newID("thr_")
	startWork := string(ids.NewWork())
	var resolves atomic.Int32
	m.config.ReplicaRecoveryBinding = func(_ context.Context, workRef, workspace, owner string) (ReplicaBinding, error) {
		if workRef != startWork || workspace != "ws_fixture" || owner != thread {
			t.Fatalf("recovery binding scope mismatch: %q %q %q", workRef, workspace, owner)
		}
		resolves.Add(1)
		return ReplicaBinding{}, errs.New(errs.Conflict, "replica_work_binding_ambiguous", "fixture has two Replica rows")
	}
	if _, err := h.store.DB().Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,work,started_at) VALUES(?,?,?,?,?,'starting',?,?)`, thread, "agt_fixture", "rti_fixture", "node_fixture", "ws_fixture", startWork, now()); err != nil {
		t.Fatal(err)
	}
	work := []host.WorkRecord{{ID: ids.WorkID(startWork)}}
	observed, err := m.Reconcile(context.Background(), work)
	if reason(err) != "replica_work_binding_ambiguous" || len(observed) != 1 || observed[0].State != host.ObservationUnknown {
		t.Fatalf("ambiguous binding did not block recovery: observed=%+v err=%v", observed, err)
	}
	var state, storedReason string
	if err := h.store.DB().QueryRow(`SELECT replica_recovery_state,coalesce(replica_recovery_reason,'') FROM p_agent_thread WHERE id=?`, thread).Scan(&state, &storedReason); err != nil || state != "blocked" || storedReason != "replica_work_binding_ambiguous" {
		t.Fatalf("blocked recovery state not persisted: %q %q %v", state, storedReason, err)
	}
	observed, err = m.Reconcile(context.Background(), work)
	if reason(err) != "replica_recovery_blocked" || len(observed) != 1 || resolves.Load() != 1 {
		t.Fatalf("blocked recovery retried unsafe resolver/finalizer: observed=%+v err=%v resolves=%d", observed, err, resolves.Load())
	}
}

func TestLaunchRejectsUnreadyInstanceBeforePersistence(t *testing.T) {
	h, m, r, _ := launchFixture(t)
	m.config.InspectInstance = func(context.Context, string) (runtime.Info, runtime.Status, error) {
		return r.Info(), runtime.Status{Ready: false, Reason: "fixture_environment_missing"}, nil
	}
	m.config.PrepareThread = func(context.Context, *ThreadPreparation, host.WorkHandle) (runtime.Runtime, runtime.ThreadSpec, error) {
		t.Fatal("运行时未就绪仍调用准备器")
		return nil, runtime.ThreadSpec{}, nil
	}
	threads, turns := count(t, h.store.DB(), "p_agent_thread"), count(t, h.store.DB(), "p_agent_turn")
	_, err := m.threadStart(context.Background(), ThreadStartInput{Identity: "agt_fixture", Task: "环境未就绪的任务"}, &launchWork{id: ids.NewWork()})
	if reason(err) != "runtime_unavailable" || errs.Normalize(err).Details["reason"] != "fixture_environment_missing" {
		t.Fatal("未保留实例未就绪原因", err)
	}
	if count(t, h.store.DB(), "p_agent_thread") != threads || count(t, h.store.DB(), "p_agent_turn") != turns {
		t.Fatal("实例未就绪仍新增线程或首回合")
	}
}

func TestLaunchHostExitAndOriginalWorkRecovery(t *testing.T) {
	ctx := context.Background()
	h, m, r, prepared := launchFixture(t)
	w := &launchWork{id: ids.NewWork()}
	finished := make(chan launchResult, 1)
	go func() {
		value, err := m.threadStart(ctx, ThreadStartInput{Identity: "agt_fixture", Task: "跨重启查房"}, w)
		finished <- launchResult{value, err}
	}()
	b := <-prepared
	await(t, m, b.Thread, func(thread Thread) bool {
		return thread.State == "idle" && len(thread.Turns) == 1 && terminal(thread.Turns[0].State)
	})
	closeModule(t, m)
	if result := <-finished; reason(result.err) != "agent_host_stopped" {
		t.Fatal(result)
	}
	h.store = testStore{db: openDB(t, h.path)}
	reopened := New(m.config)
	if err := reopened.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeModule(t, reopened) })
	observed, err := reopened.Reconcile(ctx, []host.WorkRecord{w.record()})
	if err != nil || len(observed) != 1 || observed[0].State != host.ObservationUnknown || r.starts.Load() != 2 || r.turns.Load() != 1 || r.resumes.Load() != 0 {
		t.Fatal("原Work恢复重复启动", observed, err, r.starts.Load(), r.turns.Load(), r.resumes.Load())
	}
	if _, err := reopened.threadComplete(ctx, CompleteInput{Thread: b.Thread, Plan: h.plan, Handoff: "恢复核对后收尾。"}, &launchWork{id: ids.NewWork()}); err != nil {
		t.Fatal(err)
	}
	observed, err = reopened.Reconcile(ctx, []host.WorkRecord{w.record()})
	if err != nil || len(observed) != 1 || observed[0].State != host.ObservationSucceeded || observed[0].Evidence == nil {
		t.Fatal("原Start Work未据持久收尾回执成功对账", observed, err)
	}
}

type launchResult struct {
	value any
	err   error
}
type launchRuntime struct {
	runtime.Runtime
	starts, turns, resumes atomic.Int32
	startUnknown           bool
}

func (r *launchRuntime) StartThread(ctx context.Context, spec runtime.ThreadSpec) (runtime.ThreadRef, error) {
	r.starts.Add(1)
	// 内存替身没有真实安全执行器；仅在此测试适配器消除脚本不接受的模式字段。
	spec.Policy.Mode = ""
	ref, err := r.Runtime.StartThread(ctx, spec)
	if r.startUnknown {
		return runtime.ThreadRef{}, errs.New(errs.UnknownOutcome, "fixture_start_lost", "运行时启动返回丢失")
	}
	return ref, err
}
func (r *launchRuntime) StartTurn(ctx context.Context, ref runtime.ThreadRef, in runtime.TurnInput) (runtime.TurnRef, error) {
	r.turns.Add(1)
	return r.Runtime.StartTurn(ctx, ref, in)
}
func (r *launchRuntime) ResumeThread(ctx context.Context, ref runtime.ThreadRef) (runtime.ThreadRef, error) {
	r.resumes.Add(1)
	return r.Runtime.ResumeThread(ctx, ref)
}

type launchHost struct {
	*testHost
	plan, target string
}

func (h *launchHost) Call(_ context.Context, req op.Request) op.Result {
	switch req.Name {
	case "plan.get", "plan.update":
		version := 1
		if req.Name == "plan.update" {
			version = 2
		}
		return op.Result{Data: map[string]any{"plan": map[string]any{"id": h.plan, "workspace": "ws_fixture", "session": h.target, "goal": "示例查房", "state": "done", "version": version, "steps": []map[string]any{{"ordinal": 1, "title": "完成示例", "state": "skipped"}}}}}
	case "note.add":
		return op.Result{Data: map[string]any{"note": map[string]string{"id": string(ids.NewNote())}}}
	}
	return op.Result{Err: errs.New(errs.NotFound, "fixture_op_missing", "未登记的示例协作操作")}
}

func launchFixture(t *testing.T) (*launchHost, *Module, *launchRuntime, chan ThreadPreparation) {
	t.Helper()
	fake, _ := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal", Text: "示例查房完成"}}})
	r := &launchRuntime{Runtime: nativeModeRuntime{Runtime: fake}}
	db, base, m, parent := fixture(t, r)
	h := &launchHost{testHost: base, plan: string(ids.NewPlan())}
	m.h = h
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_fixture", AgentThread: parent}
	h.backend = readyBackend{}
	h.runtime = nil
	if _, err := db.Exec(`UPDATE p_agent_identity SET mode='supervised',model='fixture' WHERE id='agt_fixture'`); err != nil {
		t.Fatal(err)
	}
	prepared := make(chan ThreadPreparation, 1)
	m.config.InspectInstance = func(ctx context.Context, _ string) (runtime.Info, runtime.Status, error) {
		status, err := r.Probe(ctx)
		return r.Info(), status, err
	}
	m.config.PrepareThread = func(ctx context.Context, b *ThreadPreparation, w host.WorkHandle) (runtime.Runtime, runtime.ThreadSpec, error) {
		stored, err := m.RunBinding(ctx, b.Thread)
		if err != nil || stored.Work != string(w.ID()) || stored.CreatorRef != parent || stored.State != "starting" {
			t.Error("签发准备前没有持久可信绑定", stored, err)
		}
		var queued int
		if err := h.store.DB().QueryRow(`SELECT count(*) FROM p_agent_turn WHERE thread=? AND ordinal=1 AND state='queued'`, b.Thread).Scan(&queued); err != nil || queued != 1 {
			t.Error("准备前首Task未持久保存", queued, err)
		}
		h.target = b.Thread
		prepared <- *b
		return r, runtime.ThreadSpec{Identity: b.Identity, Workdir: t.TempDir(), Model: runtime.ModelRef{Route: "fixture", Token: "synthetic-token"}, Policy: runtime.RuntimePolicy{Mode: b.Mode, Sandbox: "fixture"}}, nil
	}
	// The fixture explicitly declares the trusted cross-node preparation seam;
	// tests that omit it must verify that launch rejects the request.
	m.config.ReplicaPreparer = func(context.Context, *ThreadPreparation, host.WorkHandle) error { return nil }
	m.config.RuntimeForThread = func(_ context.Context, b CompletionBinding) (runtime.Runtime, error) {
		if b.StartWork == "" || b.Sandbox == "" || b.Checkout == "" {
			t.Error("运行时解析缺持久资源绑定", b)
		}
		return r, nil
	}
	m.config.CompletionCleanup = func(ctx context.Context, b CompletionBinding, w host.WorkHandle) error {
		return r.EndThread(ctx, b.Runtime)
	}
	return h, m, r, prepared
}

type launchWork struct {
	mu       sync.Mutex
	id       ids.WorkID
	attempts []host.AttemptRecord
}

func (w *launchWork) ID() ids.WorkID             { return w.id }
func (*launchWork) Stage(string, *host.Progress) {}
func (w *launchWork) Intent(kind string, data any) (host.AttemptID, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	id := ids.NewAttempt()
	w.attempts = append(w.attempts, host.AttemptRecord{ID: id, Work: w.id, Kind: kind, Intent: json.RawMessage(encode(data))})
	return id, nil
}
func (*launchWork) Outcome(host.AttemptID, any, error) error { return nil }
func (*launchWork) Cancelled() <-chan struct{}               { return nil }
func (w *launchWork) record() host.WorkRecord {
	w.mu.Lock()
	defer w.mu.Unlock()
	return host.WorkRecord{ID: w.id, Name: "agent.thread.start", Attempts: append([]host.AttemptRecord(nil), w.attempts...)}
}
