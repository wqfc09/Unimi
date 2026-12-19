package work

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
)

func waitForPoolWait(t *testing.T, db *sql.DB, previous int64) {
	t.Helper()
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for db.Stats().WaitCount <= previous {
		select {
		case <-tick.C:
		case <-timeout.C:
			t.Fatal("目标调用没有阻塞在数据库连接池")
		}
	}
}

func TestRenewCannotReviveLeaseAfterWaitingForConnection(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	first, err := store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	manager := New(first)
	lease, err := manager.Lease(ctx, "ws_test", "work", "w_old", 200*time.Millisecond, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(ctx)
	first.DB().SetMaxOpenConns(1)
	blocked, err := first.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocked.Close()
	expires := lease.expires
	waits := first.DB().Stats().WaitCount
	renewed := make(chan error, 1)
	go func() { renewed <- lease.Renew(ctx) }()
	waitForPoolWait(t, first.DB(), waits)
	<-time.After(time.Until(expires.Add(10 * time.Millisecond)))
	replacement, err := New(second).Lease(ctx, "ws_test", "work", "w_new", time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Release(ctx)
	select {
	case <-lease.Lost():
	default:
		t.Fatal("替代独占租约已经取得，旧Lost仍被阻塞的续期压住")
	}

	if err = blocked.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-renewed:
		assertCode(t, err, errs.Conflict)
	case <-time.After(time.Second):
		t.Fatal("旧租约续期没有返回")
	}
	var active int
	if err = second.DB().QueryRowContext(ctx, `SELECT count(*) FROM work_lease WHERE resource='ws_test' AND exclusive=1 AND expires_at>?`, time.Now().UnixMilli()).Scan(&active); err != nil || active != 1 {
		t.Fatalf("过期租约复活，活跃独占=%d err=%v", active, err)
	}
}

func TestCancelledIdempotencyWaiterDoesNotInventOriginalOp(t *testing.T) {
	manager, s := setup(t)
	ctx := context.Background()
	original := ids.NewOp()
	saved := manager.Idempotent(ctx, "prn_one", "key", "echo.run", original, nil, func() op.Result { return op.Result{Op: original, Data: "done"} })
	if saved.Err != nil {
		t.Fatal(saved.Err)
	}
	manager = New(s)
	s.DB().SetMaxOpenConns(1)
	blocked, err := s.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocked.Close()
	waits := s.DB().Stats().WaitCount
	firstResult := make(chan op.Result, 1)
	go func() {
		firstResult <- manager.Idempotent(ctx, "prn_one", "key", "echo.run", ids.NewOp(), nil, func() op.Result { t.Error("重试执行了已完成操作"); return op.Result{} })
	}()
	waitForPoolWait(t, s.DB(), waits)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	result := manager.Idempotent(cancelled, "prn_one", "key", "echo.run", ids.NewOp(), nil, func() op.Result { t.Error("取消的等待者执行了操作"); return op.Result{} })
	if result.Op != "" {
		t.Fatalf("数据库尚未读取却伪造原操作ID：%s", result.Op)
	}
	assertCode(t, result.Err, errs.Timeout)
	if result.Err.SideEffect != errs.SideEffectNone {
		t.Fatal("查询取消被描述为已产生新副作用")
	}
	if err = blocked.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case result = <-firstResult:
		if result.Err != nil || result.Op != original {
			t.Fatalf("未返回持久原操作：%+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("释放连接后未完成幂等查询")
	}
}
