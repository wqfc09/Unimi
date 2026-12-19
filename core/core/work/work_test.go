package work

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
)

func setup(t *testing.T) (*Manager, *store.Store) {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return New(s), s
}
func workID(t *testing.T, result op.Result) ids.WorkID {
	t.Helper()
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	b, err := json.Marshal(result.Data)
	if err != nil {
		t.Fatal(err)
	}
	var data op.WorkResult
	if err = json.Unmarshal(b, &data); err != nil {
		t.Fatal(err)
	}
	return data.Work
}
func assertCode(t *testing.T, err error, code errs.Code) {
	t.Helper()
	e, ok := err.(*errs.Error)
	if !ok || e.Code != code {
		t.Fatalf("期望 %s，得到 %v", code, err)
	}
}

func TestTransitionTable(t *testing.T) {
	legal := map[State][]State{
		Accepted:        {Preparing, Running, CancelRequested, Failed, Unknown},
		Preparing:       {WaitingApproval, Running, CancelRequested, Failed, Unknown},
		WaitingApproval: {Preparing, Running, CancelRequested, Failed, Unknown},
		Running:         {WaitingApproval, CancelRequested, Succeeded, Failed, Unknown},
		CancelRequested: {Succeeded, Failed, Cancelled, Unknown},
		Unknown:         {Preparing, Running, Succeeded, Failed, Cancelled},
	}
	states := []State{Accepted, Preparing, WaitingApproval, Running, CancelRequested, Succeeded, Failed, Cancelled, Unknown, "invalid"}
	for _, from := range states {
		for _, to := range states {
			want := false
			for _, next := range legal[from] {
				if next == to {
					want = true
				}
			}
			err := Transition(from, to)
			if want && err != nil {
				t.Fatalf("合法转换 %s -> %s：%v", from, to, err)
			}
			if !want {
				assertCode(t, err, errs.Internal)
			}
		}
	}
}

func TestIdempotencyConcurrentAndPrincipalScope(t *testing.T) {
	m, s := setup(t)
	ctx := context.Background()
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	results := make(chan op.Result, 12)
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := ids.NewOp()
			results <- m.Idempotent(ctx, "prn_one", "key", "echo.run", id, nil, func() op.Result {
				calls.Add(1)
				close(started)
				<-release
				return op.Result{Op: id, Data: map[string]string{"text": "done"}}
			})
		}()
	}
	<-started
	close(release)
	wg.Wait()
	close(results)
	var canonical ids.OpID
	for r := range results {
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		if canonical == "" {
			canonical = r.Op
		}
		if r.Op != canonical {
			t.Fatal("重复调用产生不同 op")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("执行次数：%d", calls.Load())
	}
	result := m.Idempotent(ctx, "prn_one", "key", "echo.other", ids.NewOp(), nil, func() op.Result { t.Error("不同操作重用键仍执行"); return op.Result{} })
	assertCode(t, result.Err, errs.Conflict)
	result = New(s).Idempotent(ctx, "prn_one", "key", "echo.run", ids.NewOp(), nil, func() op.Result { t.Error("重建管理器后重复执行"); return op.Result{} })
	if result.Err != nil || result.Op != canonical {
		t.Fatalf("持久化幂等失败：%+v", result)
	}
	result = m.Idempotent(ctx, "prn_two", "key", "echo.run", ids.NewOp(), nil, func() op.Result { return op.Result{Data: "another principal"} })
	if result.Err != nil || result.Op == canonical {
		t.Fatalf("Principal 未隔离：%+v", result)
	}
	if _, err := s.DB().ExecContext(ctx, `UPDATE idempotency SET expires_at=0 WHERE principal='prn_one' AND key='key'`); err != nil {
		t.Fatal(err)
	}
	result = m.Idempotent(ctx, "prn_one", "key", "echo.run", ids.NewOp(), nil, func() op.Result { return op.Result{Data: "expired"} })
	if result.Err != nil || result.Op == canonical {
		t.Fatal("过期幂等键无法重新使用")
	}
}

func TestWorkCancellationAndCompletion(t *testing.T) {
	m, s := setup(t)
	base := context.Background()
	request, cancelRequest := context.WithCancel(base)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan op.Result, 1)
	handler := func(ctx context.Context, _ any, h host.WorkHandle) (any, error) {
		h.Stage("working", &host.Progress{Done: 0, Total: 1})
		attempt, err := h.Intent("echo.write", map[string]string{"target": "test"})
		if err != nil {
			return nil, err
		}
		close(started)
		<-release
		if err := h.Outcome(attempt, map[string]string{"text": "done"}, nil); err != nil {
			return nil, err
		}
		return "finished-before-stop", nil
	}
	spec := Spec{Op: ids.NewOp(), Name: "echo.work", Plugin: "echo", Principal: "prn_one", IdempotencyKey: "work-key", ConfigVersion: 1, OnDone: func(_ context.Context, r op.Result) error { done <- r; return nil }}
	if _, err := s.DB().ExecContext(base, `INSERT INTO op_log(id,name,node,entry,started_at) VALUES(?,?,'node_test','cli',?)`, spec.Op, spec.Name, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	result := m.Start(request, spec, handler, nil)
	id := workID(t, result)
	var linkedWork ids.WorkID
	if err := s.DB().QueryRowContext(base, `SELECT work FROM op_log WHERE id=?`, spec.Op).Scan(&linkedWork); err != nil || linkedWork != id {
		t.Fatalf("操作索引未关联Work：%s %v", linkedWork, err)
	}

	cancelRequest()
	<-started
	record, err := m.Get(base, id)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != string(Running) {
		t.Fatalf("入口取消错误停止了worker：%+v", record)
	}
	if err = m.Transition(base, id, record.Version-1, WaitingApproval); err == nil {
		t.Fatal("过期 CAS 版本成功")
	} else {
		assertCode(t, err, errs.Conflict)
	}
	if err = m.RequestCancel(base, id); err != nil {
		t.Fatal(err)
	}
	record, err = m.Get(base, id)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != string(CancelRequested) || record.EndedAt != nil {
		t.Fatal("取消请求被当作实际停止")
	}
	close(release)
	final, err := m.Wait(base, id)
	if err != nil {
		t.Fatal(err)
	}
	if final.Err != nil || final.Data != "finished-before-stop" {
		t.Fatalf("取消竞态结果：%+v", final)
	}
	if observed := <-done; observed.Op != spec.Op || observed.Err != nil {
		t.Fatal("收尾回调结果错误")
	}
	record, err = m.Get(base, id)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != string(Succeeded) || record.EndedAt == nil || len(record.Attempts) != 1 || record.Attempts[0].State != "succeeded" {
		t.Fatalf("未记录完成结果：%+v", record)
	}
	duplicate := m.Start(base, Spec{Op: ids.NewOp(), Name: spec.Name, Plugin: spec.Plugin, Principal: spec.Principal, IdempotencyKey: spec.IdempotencyKey}, func(context.Context, any, host.WorkHandle) (any, error) {
		t.Error("重复长任务执行")
		return nil, nil
	}, nil)
	if duplicate.Op != result.Op || workID(t, duplicate) != id {
		t.Fatal("重复键未返回相同Work/op")
	}
	if err = m.RequestCancel(base, id); err != nil {
		t.Fatal(err)
	}
	var events int
	if err = s.DB().QueryRowContext(base, `SELECT count(*) FROM outbox WHERE resource=? AND type='work.state.changed'`, id).Scan(&events); err != nil || events != 4 {
		t.Fatalf("状态事件 %d %v", events, err)
	}
	// 确认停止后返回 context.Canceled，才记录 cancelled。
	running := make(chan struct{})
	r := m.Start(base, Spec{Op: ids.NewOp(), Name: "echo.stop", Plugin: "echo"}, func(ctx context.Context, _ any, _ host.WorkHandle) (any, error) {
		close(running)
		<-ctx.Done()
		return nil, ctx.Err()
	}, nil)
	stopID := workID(t, r)
	<-running
	if err = m.RequestCancel(base, stopID); err != nil {
		t.Fatal(err)
	}
	stopped, err := m.Wait(base, stopID)
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, stopped.Err, errs.Cancelled)
	uncertainRunning := make(chan struct{})
	uncertain := m.Start(base, Spec{Op: ids.NewOp(), Name: "echo.unknown", Plugin: "echo"}, func(ctx context.Context, _ any, _ host.WorkHandle) (any, error) {
		close(uncertainRunning)
		<-ctx.Done()
		return nil, errs.Wrap(ctx.Err(), errs.UnknownOutcome, "external_request_sent", "请求已发出，尚无回执")
	}, nil)
	uncertainID := workID(t, uncertain)
	<-uncertainRunning
	if err = m.RequestCancel(base, uncertainID); err != nil {
		t.Fatal(err)
	}
	uncertainResult, err := m.Wait(base, uncertainID)
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, uncertainResult.Err, errs.UnknownOutcome)

}

type reconcileFunc func(context.Context, []host.WorkRecord) ([]host.Observation, error)

func (f reconcileFunc) Reconcile(ctx context.Context, records []host.WorkRecord) ([]host.Observation, error) {
	return f(ctx, records)
}

func TestRestartUnknownAndExplicitReconciliation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	unknownID, knownID := ids.NewWork(), ids.NewWork()
	now := time.Now().UnixMilli()
	for _, id := range []ids.WorkID{unknownID, knownID} {
		plugin := "unknown"
		if id == knownID {
			plugin = "known"
		}
		attempt := ids.NewAttempt()
		if _, err = s.DB().ExecContext(ctx, `INSERT INTO work(id,op,name,plugin,config_version,state,created_at,updated_at) VALUES(?,?,?,?,1,'running',?,?)`, id, ids.NewOp(), "echo.work", plugin, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err = s.DB().ExecContext(ctx, `INSERT INTO work_attempt(id,work,ordinal,kind,intent,state,started_at) VALUES(?,?,1,'echo.write','{"target":"test"}','started',?)`, attempt, id, now); err != nil {
			t.Fatal(err)
		}
	}
	pendingOp := ids.NewOp()
	if _, err = s.DB().ExecContext(ctx, `INSERT INTO idempotency(principal,key,op_name,op,expires_at) VALUES('prn_one','pending','echo.sync',?,?)`, pendingOp, now+int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := New(s)
	known := reconcileFunc(func(ctx context.Context, records []host.WorkRecord) ([]host.Observation, error) {
		if len(records) != 1 {
			t.Fatal("对账分组错误")
		}
		record := records[0]
		if record.State != string(Unknown) || record.Attempts[0].State != "unknown" {
			t.Fatal("恢复时伪装为运行中")
		}
		return []host.Observation{{Work: record.ID, State: host.ObservationSucceeded, Data: "confirmed", Evidence: &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "echo:observed-receipt", ObservedAt: time.Now().UTC()}}}, nil
	})
	noEvidence := reconcileFunc(func(context.Context, []host.WorkRecord) ([]host.Observation, error) { return nil, nil })

	if err = m.Recover(ctx, map[string]host.Reconciler{"known": known, "unknown": noEvidence}); err != nil {
		t.Fatal(err)
	}
	unknownRecord, err := m.Get(ctx, unknownID)
	if err != nil {
		t.Fatal(err)
	}
	if unknownRecord.State != string(Unknown) || unknownRecord.EndedAt != nil || unknownRecord.Attempts[0].State != "unknown" {
		t.Fatalf("未知副作用被猜成已完成：%+v", unknownRecord)
	}
	knownRecord, err := m.Get(ctx, knownID)
	if err != nil {
		t.Fatal(err)
	}
	if knownRecord.State != string(Succeeded) || knownRecord.EndedAt == nil || knownRecord.Attempts[0].State != "unknown" {
		t.Fatal("明确证据未完成对账")
	}
	result := m.Idempotent(ctx, "prn_one", "pending", "echo.sync", ids.NewOp(), nil, func() op.Result { t.Fatal("重启后重复执行未知操作"); return op.Result{} })
	if result.Op != pendingOp {
		t.Fatal("未知结果没有保留原op")
	}
	assertCode(t, result.Err, errs.UnknownOutcome)
}

func TestLeaseExclusionRenewalAndExpiry(t *testing.T) {
	m, _ := setup(t)
	ctx := context.Background()
	lease, err := m.Lease(ctx, "ws_test", "work", "w_first", time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Lease(ctx, "ws_test", "work", "w_second", time.Second, false); err == nil {
		t.Fatal("独占租约未阻止竞争者")
	} else {
		assertCode(t, err, errs.Conflict)
	}
	if err = lease.Renew(ctx); err != nil {
		t.Fatal(err)
	}
	if err = lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err = lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	short, err := m.Lease(ctx, "ws_test", "work", "w_second", 20*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.Lease(ctx, "ws_test", "work", "w_third", time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release(ctx)
	select {
	case <-short.Lost():
	case <-time.After(time.Second):
		t.Fatal("过期租约没有通知Lost")
	}
	assertCode(t, short.Renew(ctx), errs.Conflict)
}

func TestLeaseAuthorityRecorded(t *testing.T) {
	m, s := setup(t)
	ctx := context.Background()
	lease, err := m.LeaseWithAuthority(ctx, "ws_authority", "work", "w_authority", time.Second, true, "prn_issuer", "op_parent")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(ctx)
	var issuer, parent string
	if err := s.DB().QueryRowContext(ctx, `SELECT issuer,parent FROM work_lease WHERE id=?`, lease.ID()).Scan(&issuer, &parent); err != nil {
		t.Fatal(err)
	}
	if issuer != "prn_issuer" || parent != "op_parent" {
		t.Fatalf("租约授权链未保存：issuer=%q parent=%q", issuer, parent)
	}
}
